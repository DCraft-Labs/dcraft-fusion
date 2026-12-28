"""Loading single tables of a connection again, while everything else goes on."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, NamedTuple, Optional, Sequence
from uuid import UUID, uuid4

from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.models.capture_choices import CaptureTableReload
from app.models.connection import Connection, Stream
from app.models.monitoring import InitialLoadCheckpoint as Checkpoint
from app.services.platform import capture_loads


class KeyRange(NamedTuple):
    """Keys from ``first`` to ``last``, both included. An empty end is open."""
    first: Any = None
    last: Any = None


WHOLE = KeyRange()


def request(db: Session, connection: Connection, streams: Sequence[Stream], user_id: Optional[UUID], keys: KeyRange = WHOLE) -> str:
    """Asks the worker to load these tables again for this connection only. The caller commits."""
    capture_loads.lock(db, connection.source_id)
    tag, now = uuid4(), datetime.now(timezone.utc)
    values = {"reload_tag": tag, "key_from": keys.first, "key_to": keys.last, "requested_at": now, "requested_by": user_id}
    for stream in streams:
        db.execute(pg_insert(CaptureTableReload).values(stream_id=stream.stream_id, **values)
                   .on_conflict_do_update(index_elements=["stream_id"], set_=values))
    db.query(Checkpoint).filter(Checkpoint.stream_id.in_([s.stream_id for s in streams])).delete(synchronize_session=False)
    connection.initial_load_completed = False
    connection.initial_load_completed_at = None
    connection.initial_load_started_at = now
    return str(tag)


def tags(db: Session, stream_ids: Sequence[UUID]) -> Dict[UUID, str]:
    rows = db.query(CaptureTableReload.stream_id, CaptureTableReload.reload_tag).filter(CaptureTableReload.stream_id.in_(stream_ids))
    return {stream_id: str(tag) for stream_id, tag in rows}


def for_workers(db: Session, source_ids: Sequence[UUID]) -> Dict[UUID, List[Dict[str, Any]]]:
    """By source, what was asked for on the tables that are being copied."""
    rows = (db.query(Connection.source_id, Stream, CaptureTableReload)
            .join(Stream, Stream.connection_id == Connection.connection_id)
            .join(CaptureTableReload, CaptureTableReload.stream_id == Stream.stream_id)
            .filter(Connection.source_id.in_(source_ids), Connection.is_deleted.is_(False), Connection.status == "active",
                    Stream.is_enabled.is_(True))
            .order_by(Stream.stream_id))
    out: Dict[UUID, List[Dict[str, Any]]] = {}
    for source_id, stream, asked in rows:
        out.setdefault(source_id, []).append({
            "connection_id": str(stream.connection_id), "schema_name": stream.source_schema_name or "",
            "table_name": stream.source_table_name, "tag": str(asked.reload_tag),
            "key_from": asked.key_from, "key_to": asked.key_to})
    return out
