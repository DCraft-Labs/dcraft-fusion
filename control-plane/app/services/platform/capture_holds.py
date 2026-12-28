"""A change of a table for which a connection waits until a person decides.

The worker registers every new column list before it sends the first row with it. That call is
where it is decided: an answer 423 stops the source at this place, with the reason, and its
position stays. A source is read once for all of its connections, so all of them wait.
"""
from __future__ import annotations

import hashlib
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional, Sequence
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.models.capture_choices import CaptureColumns, CaptureHold
from app.models.connection import Connection, Stream
from app.models.platform import TableSchema
from app.models.system import Alert
from app.services.platform import capture_columns, capture_modes, capture_renames

try:
    from app.services.platform.contracts_gate import breaks
except ImportError:  # the module for data contracts is not part of this version
    breaks = None

WAITING, CONTINUED, RELOADED, GONE = "waiting", "continued", "reloaded", "gone"
DECIDED = (CONTINUED, RELOADED)
CONTRACT = "contract"
ASKS = "waits for a decision"
WIDER = {("int", "long"), ("float", "double"), ("int", "double")}  # every old value fits the new type


def compare(before: TableSchema, columns: Sequence[Dict[str, Any]], keys: Sequence[str], renamed: Dict[str, str], own_keys: bool) -> List[Dict[str, str]]:
    """What a reader of the copy would stumble over. New columns are not among it."""
    old, new = {c["name"]: c for c in before.columns or []}, {c["name"]: c for c in columns}
    out = []
    for name, column in old.items():
        if name in new:
            if not _fits(column, new[name]):
                out.append({"kind": "type", "text": f"The column {name} changed its type from {_type(column)} to {_type(new[name])}."})
        elif renamed.get(name) in new and renamed[name] not in old:
            out.append({"kind": "renamed", "text": f"The column {name} is called {renamed[name]} now."})
        else:
            out.append({"kind": "removed", "text": f"The column {name} does not exist any more."})
    if own_keys and [renamed.get(k, k) for k in before.primary_keys or []] != list(keys):
        out.append({"kind": "key", "text": f"The primary key changed from {', '.join(before.primary_keys or []) or 'none'} to {', '.join(keys) or 'none'}."})
    return out


def _type(c: Dict[str, Any]) -> str:
    return f"decimal({c.get('precision')}, {c.get('scale')})" if c["type"] == "decimal" else c["type"]


def _fits(old: Dict[str, Any], new: Dict[str, Any]) -> bool:
    if old["type"] == new["type"] == "decimal":
        whole = [(c.get("precision") or 0) - (c.get("scale") or 0) for c in (old, new)]
        return whole[1] >= whole[0] and (new.get("scale") or 0) >= (old.get("scale") or 0)
    return old["type"] == new["type"] or (old["type"], new["type"]) in WIDER


def require(db: Session, connection: Connection, schema: str, table: str, columns: List[Dict[str, Any]], keys: List[str], fingerprint: str) -> None:
    """Raises 423 while somebody has to decide about this new column list."""
    stream = (db.query(Stream).filter(Stream.connection_id == connection.connection_id, func.coalesce(Stream.source_schema_name, "") == (schema or ""),
                                      Stream.source_table_name == table).first())
    if stream is None:
        return
    hold = db.query(CaptureHold).filter_by(stream_id=stream.stream_id, fingerprint=fingerprint).first()
    if hold is not None and hold.status in DECIDED:
        return
    changes = _changes(db, connection, stream, columns, keys)
    if hold is None or hold.status != WAITING or not changes:
        db.query(CaptureHold).filter_by(stream_id=stream.stream_id, status=WAITING).update({"status": GONE}, synchronize_session=False)
    if changes:
        values = {"changes": changes, "status": WAITING}
        db.execute(pg_insert(CaptureHold).values(stream_id=stream.stream_id, connection_id=connection.connection_id, fingerprint=fingerprint, **values)
                   .on_conflict_do_update(index_elements=["stream_id", "fingerprint"], set_=values))
    db.commit()
    if changes:
        name = f"{schema}.{table}" if schema else table
        raise HTTPException(status.HTTP_423_LOCKED, detail=(
            f"{name} changed: {' '.join(c['text'] for c in changes)} The connection '{connection.connection_name}' {ASKS}. "
            "Open it and choose 'Continue' or 'Load again'. Until then nothing of this source is copied, and its position stays."))


def _changes(db: Session, connection: Connection, stream: Stream, columns: List[Dict[str, Any]], keys: List[str]) -> List[Dict[str, str]]:
    changes: List[Dict[str, str]] = []
    row = capture_modes.row_of(db, connection.connection_id)
    if row is not None and row.on_breaking_change == capture_modes.HOLD:
        schema, table = stream.source_schema_name or "", stream.source_table_name
        before = (db.query(TableSchema).filter_by(connection_id=connection.connection_id, source_schema=schema, source_table=table)
                  .order_by(TableSchema.schema_id.desc()).first())
        if before is not None:
            choice = db.get(CaptureColumns, stream.stream_id)
            renamed = {capture_columns.name_sent(choice, old): capture_columns.name_sent(choice, new) for old, new in
                       capture_renames.since(db, connection.source_id, schema, table, before.created_at).items()}
            changes = compare(before, columns, keys, renamed, own_keys=not stream.primary_keys)
    if breaks is not None:
        changes += [{"kind": CONTRACT, "text": text} for text in breaks(db, connection, stream, columns, keys)]
    return changes


def waiting(db: Session, connection_id: UUID) -> List[Any]:
    return (db.query(CaptureHold, Stream).join(Stream, Stream.stream_id == CaptureHold.stream_id)
            .filter(CaptureHold.connection_id == connection_id, CaptureHold.status == WAITING).order_by(CaptureHold.opened_at).all())


def decide(hold: CaptureHold, decision: str, user_id: Optional[UUID]) -> None:
    """The caller commits. The worker begins again within a minute, see ``tags``."""
    hold.status, hold.decided_at, hold.decided_by = decision, datetime.now(timezone.utc), user_id


def tell_decided(db: Session, connection: Connection) -> None:
    """The alert asked for a decision. It stays open until the worker reads again, but asks no more."""
    db.flush()
    others = db.query(CaptureHold).join(Connection, Connection.connection_id == CaptureHold.connection_id).filter(
        Connection.source_id == connection.source_id, CaptureHold.status == WAITING)
    if others.first() is None:
        of_source = db.query(Connection.connection_id).filter(Connection.source_id == connection.source_id)
        (db.query(Alert).filter(Alert.connection_id.in_(of_source), Alert.alert_type == "capture_stopped", Alert.resolved.is_(False), Alert.message.contains(ASKS))
         .update({"message": "Somebody has decided about the change of the table. The capture worker goes on within a minute."}, synchronize_session=False))


def stop_holding(db: Session, connection: Connection, user_id: Optional[UUID]) -> None:
    """The connection goes on after every change from now on. What breaks a contract still needs a decision."""
    for hold, _ in waiting(db, connection.connection_id):
        if not any(c["kind"] == CONTRACT for c in hold.changes):
            decide(hold, CONTINUED, user_id)
    tell_decided(db, connection)


def tags(db: Session, source_ids: Sequence[UUID]) -> Dict[UUID, str]:
    """By source, a text that changes with every decision, so that a stopped worker begins again at once."""
    rows = (db.query(Connection.source_id, func.count(), func.max(CaptureHold.decided_at))
            .join(CaptureHold, CaptureHold.connection_id == Connection.connection_id)
            .filter(Connection.source_id.in_(source_ids), CaptureHold.status.in_(DECIDED)).group_by(Connection.source_id))
    return {source_id: hashlib.sha256(f"{count} {last}".encode()).hexdigest()[:16] for source_id, count, last in rows}
