"""First loads done by the Rust capture worker (source types named in CAPTURE_FIRST_LOAD).

The worker loads by itself and reports each table here. A connection's load has finished when
all its enabled streams are loaded. A reload is a new tag on the source: the worker starts the
source over when it sees one, and reports that carry an older tag are ignored.
"""
from __future__ import annotations

import json
import logging
import os
from datetime import datetime, timezone
from typing import Dict, List, NamedTuple, Optional, Sequence, Set
from uuid import UUID, uuid4

from fastapi import HTTPException, status
from sqlalchemy import and_, case, exists, func
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app import connectors
from app.config import settings
from app.models.capture import CaptureReload
from app.models.connection import Connection, Stream
from app.models.monitoring import InitialLoadCheckpoint as Checkpoint
from app.models.source_destination import Source
from app.services import resource_ledger

log = logging.getLogger(__name__)


class TableReport(NamedTuple):
    connection_id: UUID
    schema_name: str
    table_name: str
    status: str  # running | completed | failed
    rows: Optional[int]  # empty: not known, keep what was reported before
    rows_estimated: Optional[int]
    tag: Optional[str] = None  # the reload of this one table that the worker is at


def dest_needs_transform_worker(dest_connector_type: str, snapshot_mode: str) -> bool:
    """Whether a connection goes through a stream (transform-worker or lake sink). Only
    PostgreSQL destinations with ``snapshot_mode=inline`` do not: cdc_consumer.py writes those.
    Mirrored by ``cdc_consumer._dest_needs_transform_worker``."""
    if (dest_connector_type or "").lower() in ("postgres", "postgresql"):
        return str(snapshot_mode or "inline").lower() == "transform_worker"
    return True


def kind_of(endpoint) -> str:
    definition = endpoint.connector_definition if endpoint is not None else None
    return (definition.connector_type or "") if definition is not None else ""


def loaded_by_capture(connection: Connection) -> bool:
    """Whether a capture worker does the first load and reports it: Rust, or the connect service."""
    return loaded_between(connection.source, connection.destination)


def loaded_between(source, destination) -> bool:
    if connectors.find("source", kind_of(source)):
        return True
    if not settings.capture_loads_type(kind_of(source)) or destination is None:
        return False
    return dest_needs_transform_worker(kind_of(destination) or "postgres", _config(destination).get("snapshot_mode"))


def _config(destination) -> dict:
    config = destination.connection_config or {}
    if isinstance(config, str):
        try:
            config = json.loads(config)
        except ValueError:
            return {}
    return config if isinstance(config, dict) else {}


def require_loader(db: Session, connection: Connection, again: bool = False) -> None:
    """Refuses to start a connection whose tables nobody would load. ``again``: all tables are to be loaded."""
    source, destination = connection.source, connection.destination
    if loaded_by_capture(connection) or destination is None:
        return
    if not dest_needs_transform_worker(kind_of(destination) or "postgres", _config(destination).get("snapshot_mode")):
        return  # cdc_consumer.py loads it
    kind = kind_of(source).lower()
    if kind == "mongodb" and kind_of(destination) == "iceberg" and os.getenv("RUST_MONGO_WORKER_ENABLED", "").lower() in ("1", "true", "yes"):
        return  # the older MongoDB worker loads for the lake by itself
    if not again and connection.initial_load_completed and not _never_loaded(db, connection):
        return  # nothing left to load, only changes to follow
    setting = {"mariadb": "mysql", "postgresql": "postgres"}.get(kind, kind)
    raise HTTPException(status.HTTP_409_CONFLICT, detail=(
        f"Nobody would load the tables of this connection: first loads from {kind or 'this source'} are switched off. "
        f"Ask your administrator to start the capture worker and to add {setting or 'the type'} to CAPTURE_FIRST_LOAD."))


def _never_loaded(db: Session, connection: Connection) -> bool:
    """Whether a table was added after the first load. Very old connections have no checkpoints: they count as loaded."""
    states = db.query(Checkpoint.stream_id, Checkpoint.status).filter(Checkpoint.connection_id == connection.connection_id).all()
    if not states:
        return False
    unfinished = {stream for stream, state in states if state != "completed"}
    loaded = {stream for stream, _ in states} - unfinished
    enabled = db.query(Stream.stream_id).filter(Stream.connection_id == connection.connection_id, Stream.is_enabled.is_(True))
    return any(stream not in loaded for (stream,) in enabled)


def reload_tags(db: Session, source_ids: Sequence[UUID]) -> Dict[UUID, str]:
    rows = db.query(CaptureReload.source_id, CaptureReload.reload_tag).filter(CaptureReload.source_id.in_(source_ids))
    return {source_id: str(tag) for source_id, tag in rows}


def lock(db: Session, source_id: UUID) -> bool:
    """Reports and reload requests of one source take turns. False when there is no such source."""
    return db.query(Source.source_id).filter(Source.source_id == source_id).with_for_update(key_share=True).first() is not None


def reloaded_together(db: Session, source_id: UUID) -> List[Connection]:
    """A source is read once for all its connections, so they are also reloaded together."""
    active = db.query(Connection).filter(
        Connection.source_id == source_id, Connection.is_deleted.is_(False), Connection.status == "active",
    ).order_by(Connection.connection_name)
    return [c for c in active if loaded_by_capture(c)]


def request_reload(db: Session, source_id: UUID, user_id: Optional[UUID]) -> tuple[str, List[Connection]]:
    """Asks for a new first load of a source. The caller commits. Returns the tag and the
    connections that are loaded again."""
    lock(db, source_id)
    tag, now = uuid4(), datetime.now(timezone.utc)
    values = {"reload_tag": tag, "requested_at": now, "requested_by": user_id}
    db.execute(pg_insert(CaptureReload).values(source_id=source_id, **values)
               .on_conflict_do_update(index_elements=["source_id"], set_=values))
    connections = reloaded_together(db, source_id)
    for connection in connections:
        connection.initial_load_completed = False
        connection.initial_load_completed_at = None
        connection.initial_load_started_at = now
    db.query(Checkpoint).filter(Checkpoint.connection_id.in_([c.connection_id for c in connections])).delete(synchronize_session=False)
    return str(tag), connections


def record_report(db: Session, source_id: UUID, reload: Optional[str], error: str, tables: Sequence[TableReport]) -> Optional[int]:
    """Saves a worker's report and commits. Returns the number of streams it was about, or None
    when it belongs to a load that was replaced by a newer reload."""
    if not lock(db, source_id) or reload_tags(db, [source_id]).get(source_id) != reload:
        db.rollback()
        return None
    from app.services.platform import capture_tables

    wanted = {(t.connection_id, t.schema_name, t.table_name): t for t in tables}
    streams = (
        db.query(Stream.stream_id, Stream.connection_id, Stream.source_schema_name, Stream.source_table_name)
        .join(Connection, Connection.connection_id == Stream.connection_id)
        .filter(
            Connection.source_id == source_id, Connection.is_deleted.is_(False), Stream.is_enabled.is_(True),
            Stream.connection_id.in_({t.connection_id for t in tables}),
            Stream.source_table_name.in_({t.table_name for t in tables}),
        )
    )
    found = [(s, wanted.get((s.connection_id, s.source_schema_name or "", s.source_table_name))) for s in streams]
    asked = capture_tables.tags(db, [s.stream_id for s, t in found if t is not None])
    # A late report of a load that was asked for again says nothing about the new one.
    found = [(s, t) for s, t in found if t is not None and t.tag == asked.get(s.stream_id)]
    for counted in (True, False):
        _save(db, [(s, t) for s, t in found if (t.rows is not None) == counted], error, counted)
    # Rows of the partitions that a transform-worker loaded before this type was handed over.
    db.query(Checkpoint).filter(
        Checkpoint.stream_id.in_([s.stream_id for s, _ in found]), Checkpoint.chunk_seq != 0,
    ).delete(synchronize_session=False)
    finished = _update_connections(db, {s.connection_id for s, _ in found})
    db.commit()
    for connection_id in finished:
        try:
            resource_ledger.release_transient(str(connection_id))
        except Exception:
            log.warning("the load capacity of connection %s was not released", connection_id, exc_info=True)
    return len(found)


def _save(db: Session, found: list, error: str, counted: bool) -> None:
    if not found:
        return
    now = datetime.now(timezone.utc)
    insert = pg_insert(Checkpoint).values([
        {
            "connection_id": s.connection_id, "stream_id": s.stream_id, "chunk_seq": 0, "total_chunks": 1,
            "source_table": s.source_table_name, "status": t.status,
            "rows_written": t.rows or 0, "rows_estimated": t.rows_estimated,
            "error": (error or None) if t.status == "failed" else None,
            "started_at": now, "last_updated_at": now,
            "completed_at": now if t.status == "completed" else None,
        }
        for s, t in found
    ])
    new, was_done = insert.excluded, Checkpoint.status == "completed"
    changes = {
        "status": new.status, "error": new.error, "total_chunks": new.total_chunks,
        "source_table": new.source_table, "last_updated_at": new.last_updated_at,
        "rows_estimated": func.coalesce(new.rows_estimated, Checkpoint.rows_estimated),
        "started_at": case((and_(was_done, new.status != "completed"), new.started_at), else_=Checkpoint.started_at),
        "completed_at": case((and_(was_done, new.status == "completed"), Checkpoint.completed_at), else_=new.completed_at),
    }
    if counted:
        changes["rows_written"] = new.rows_written
    db.execute(insert.on_conflict_do_update(index_elements=["connection_id", "stream_id", "chunk_seq"], set_=changes))


def _update_connections(db: Session, connection_ids: Set[UUID]) -> List[UUID]:
    """Sets or clears "load finished", which a stream added later can undo. Returns the
    connections that finished now."""
    if not connection_ids:
        return []
    loaded = exists().where(Checkpoint.stream_id == Stream.stream_id, Checkpoint.chunk_seq == 0, Checkpoint.status == "completed")
    unfinished = {
        row.connection_id for row in db.query(Stream.connection_id).filter(
            Stream.connection_id.in_(connection_ids), Stream.is_enabled.is_(True), ~loaded,
        ).distinct()
    }
    now, finished = datetime.now(timezone.utc), []
    for connection in db.query(Connection).filter(Connection.connection_id.in_(connection_ids)):
        done = connection.connection_id not in unfinished
        if done and not connection.initial_load_completed:
            connection.initial_load_completed = True
            connection.initial_load_completed_at = now
            finished.append(connection.connection_id)
        elif not done and (connection.initial_load_completed or connection.initial_load_started_at is None):
            connection.initial_load_completed = False
            connection.initial_load_completed_at = None
            connection.initial_load_started_at = now
    return finished


def load_state(db: Session, connection: Connection) -> dict:
    """Phase, error and time of the last report, in the words of the initial-load endpoints."""
    mine = Checkpoint.connection_id == connection.connection_id
    statuses = {status for (status,) in db.query(Checkpoint.status).filter(mine).distinct()}
    error = None
    if connection.initial_load_completed:
        phase = "completed"
    elif "failed" in statuses:
        phase = "failed"
        error = db.query(Checkpoint.error).filter(mine, Checkpoint.status == "failed", Checkpoint.error.isnot(None)).limit(1).scalar()
    elif statuses:
        phase = "running"
    else:
        phase = "enqueued" if connection.initial_load_started_at else "idle"
    updated_at = db.query(func.max(Checkpoint.last_updated_at)).filter(mine).scalar()
    started_at = connection.initial_load_started_at
    return {
        "phase": phase,
        "error": error,
        "started_at": started_at.isoformat() if started_at else None,
        "updated_at": updated_at.isoformat() if updated_at else None,
    }
