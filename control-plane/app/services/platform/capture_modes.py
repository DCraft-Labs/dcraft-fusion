"""How a connection copies: once and then the changes, one full copy at a time, or only changes from now on.

A connection that copies once runs like every other one until all its rows are at the
destination. Then its status is ``completed`` and nothing is read any more, until a person or
its schedule starts the next copy. That one also removes the rows that are gone at the source.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import Dict, Iterable, List, Optional, Set
from uuid import UUID

import redis
from fastapi import HTTPException, status
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app import connectors
from app.config import settings
from app.models.capture_choices import CaptureMode
from app.models.connection import Connection
from app.models.system import Alert
from app.services.platform import capture_loads, capture_slots, capture_tables, residency_gate
from app.services.platform.capture_streams import LANES

log = logging.getLogger(__name__)

FOLLOW, ONCE, CHANGES = "follow", "once", "changes"
COMPLETED = "completed"
CONTINUE, HOLD = "continue", "hold"
NOT_STARTED = "copy_not_started"
SHORTEST_REPEAT = 15  # minutes

ONLY_CHANGES = ("Rows that exist now are not copied, only what changes from the start on. A row appears at the destination when it "
                "changes the next time, so counts and sums will not match the source. Changes made while the connection is paused are missing too.")
NOTHING_LOADED = "This connection copies only changes. Let it copy everything first (how it copies: everything, then the changes)."


def _now() -> datetime:
    return datetime.now(timezone.utc)


def _default(connection: Connection) -> str:
    """Connections of older versions that were made for scheduled or manual runs copied everything once per run."""
    return FOLLOW if (connection.sync_type or "").upper() in ("CDC", "REALTIME") else ONCE


def row_of(db: Session, connection_id: UUID) -> Optional[CaptureMode]:
    return db.query(CaptureMode).filter(CaptureMode.connection_id == connection_id).first()


def mode_of(db: Session, connection: Connection) -> str:
    row = row_of(db, connection.connection_id)
    return row.copy_mode if row is not None else _default(connection)


def modes_of(db: Session, connections: Iterable[Connection]) -> Dict[UUID, str]:
    found = {c.connection_id: _default(c) for c in connections}
    for row in db.query(CaptureMode).filter(CaptureMode.connection_id.in_(list(found))):
        found[row.connection_id] = row.copy_mode
    return found


def why_not(connection: Connection, mode: str) -> Optional[str]:
    """Why this connection cannot copy in this way, or None when it can."""
    if mode == FOLLOW:
        return None
    if not capture_loads.loaded_by_capture(connection):
        return ("This connection can only copy everything and then follow the changes. The other ways need a capture worker that also does "
                "the first copy (setting CAPTURE_FIRST_LOAD), and do not work for PostgreSQL destinations that are written the older way "
                "(snapshot mode 'inline').")
    kind = capture_loads.kind_of(connection.source)
    connector = connectors.find("source", kind)
    if mode == ONCE and connector and (connector.group == "streams" or kind == "webhook"):
        return f"A source of the type {kind} has no end, so it cannot be copied once."
    if mode == CHANGES and connector:
        return f"Sources of the type {kind} always begin with a full copy, so the first copy cannot be left out."
    return None


def require_possible(db: Session, connection: Connection) -> None:
    """Refuse to start a connection that would not copy in the way that was chosen."""
    reason = why_not(connection, mode_of(db, connection))
    if reason:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=reason)


def save(db: Session, connection: Connection, values: Dict, user_id: Optional[UUID]) -> CaptureMode:
    values = {**values, "updated_at": _now(), "updated_by": user_id}
    db.execute(pg_insert(CaptureMode).values(connection_id=connection.connection_id, **values)
               .on_conflict_do_update(index_elements=["connection_id"], set_=values))
    return (db.query(CaptureMode).filter(CaptureMode.connection_id == connection.connection_id)
            .populate_existing().one())


def change(db: Session, connection: Connection, mode: str, values: Dict, user_id: Optional[UUID]) -> str:
    """Save how a connection copies, and do what the change needs. Returns what happens now. The caller commits."""
    before, connection.sync_type = mode_of(db, connection), "CDC"
    values = {**values, "copy_mode": mode}
    if mode != ONCE:
        values.update(repeat_minutes=None, next_copy_at=None)
    elif values.get("repeat_minutes") and values.get("next_copy_at") is None:
        row = row_of(db, connection.connection_id)
        since = (row.last_copy_at if row is not None else None) or _now()
        values["next_copy_at"] = next_time(since, values["repeat_minutes"], _now())
    save(db, connection, values, user_id)
    if connection.status == "draft" or before == mode:
        return "Saved."
    if mode == ONCE:
        capture_slots.connection_changed(db, connection)
        if connection.status == "active" and connection.initial_load_completed:
            connection.status = COMPLETED
            save(db, connection, {"copy_mode": ONCE, "last_copy_at": _now()}, user_id)
            return "Saved. Changes are no longer followed. The copy stays as it is now until you start the next one."
        return "Saved. The connection ends as completed once every row is copied."
    if mode == CHANGES:
        if connection.status == COMPLETED:
            connection.status = "paused"
            return "Saved. The connection is paused: resume it to copy changes from then on. Changes since the last copy are not copied."
        return "Saved. The first copy ends where it is, and only changes are copied from now on."
    # What was not followed until now is missing in the copy.
    if connection.status == COMPLETED:
        connection.status = "paused"
        _load_all(db, connection, user_id)
        return "Saved. The connection is paused: resume it to copy everything again and then follow the changes."
    _load_all(db, connection, user_id)
    return "Saved. Everything is copied again, and changes are followed from now on."


def _load_all(db: Session, connection: Connection, user_id: Optional[UUID]) -> None:
    streams = [s for s in connection.streams if s.is_enabled]
    if streams:
        capture_tables.request(db, connection, streams, user_id)


def before_start(db: Session, connection: Connection, user_id: Optional[UUID] = None) -> None:
    """Call when a connection becomes active. One that copies once then begins a new copy."""
    if mode_of(db, connection) != ONCE:
        return
    if connection.initial_load_started_at is not None:
        _load_all(db, connection, user_id)
    save(db, connection, {"copy_mode": ONCE}, user_id)


def start_again(db: Session, connection: Connection, user_id: Optional[UUID] = None) -> None:
    """Begin the next copy of a connection that copies once. The caller commits."""
    residency_gate.require(db, connection)
    require_possible(db, connection)
    before_start(db, connection, user_id)
    connection.status = "active"
    connection.initial_load_started_at = _now()
    try:
        from app.services import resource_ledger
        resource_ledger.ensure_baseline_reservation(str(connection.connection_id))
    except Exception:  # only counts capacity; the copy itself does not depend on it
        log.warning("connection %s: its capacity was not reserved", connection.connection_id, exc_info=True)


def next_time(since: datetime, minutes: int, now: datetime) -> datetime:
    """The first time after now that is a whole number of intervals after `since`, so that a daily copy keeps its hour."""
    step = timedelta(minutes=minutes)
    return since + step * max(1, (now - since) // step + 1)


# --- what the background task does -----------------------------------------------------------------

def start_due(db: Session) -> None:
    due = (db.query(Connection, CaptureMode).join(CaptureMode, CaptureMode.connection_id == Connection.connection_id)
           .filter(Connection.is_deleted.is_(False), Connection.status == COMPLETED, CaptureMode.copy_mode == ONCE,
                   CaptureMode.repeat_minutes.isnot(None), CaptureMode.next_copy_at <= _now()).all())
    for connection_id, planned in [(c.connection_id, m.next_copy_at) for c, m in due]:
        connection = (db.query(Connection).filter(Connection.connection_id == connection_id)
                      .populate_existing().with_for_update(skip_locked=True).first())
        if connection is None or connection.status != COMPLETED:
            db.rollback()
            continue
        row = row_of(db, connection_id)
        after = next_time(planned, row.repeat_minutes, _now())
        try:
            start_again(db, connection)
            save(db, connection, {"next_copy_at": after}, None)
            _tell(db, connection, None)
        except HTTPException as refused:
            db.rollback()
            connection = db.get(Connection, connection_id)
            save(db, connection, {"next_copy_at": after}, None)
            _tell(db, connection, str(refused.detail))
        db.commit()


def _tell(db: Session, connection: Connection, problem: Optional[str]) -> None:
    """One open alert while planned copies do not start; closed by the next one that does."""
    alert = db.query(Alert).filter(Alert.connection_id == connection.connection_id, Alert.alert_type == NOT_STARTED,
                                   Alert.resolved.is_(False)).first()
    if problem is None:
        if alert is not None:
            alert.resolved, alert.resolved_at, alert.resolution_notes = True, _now(), "A later copy has started"
        return
    if alert is None:
        alert = Alert(connection_id=connection.connection_id, bank_id=connection.bank_id, sub_tenant_id=connection.sub_tenant_id,
                      alert_type=NOT_STARTED, resolved=False)
        db.add(alert)
    alert.severity, alert.title = "warning", f"The planned copy of {connection.connection_name} did not start"[:500]
    alert.message = f"{problem} The copy at the destination stays as it was. The next try is at the next planned time."


Waiting = Dict[UUID, Dict[str, str]]


def complete_copied(db: Session, waiting: Waiting) -> None:
    """Ends connections that copy once when the destination has every row.

    ``waiting`` keeps, per connection, the last message there was in its streams when the load
    ended. Later messages are changes of other tables of the same source, and need no wait.
    """
    loaded = (db.query(Connection).filter(Connection.is_deleted.is_(False), Connection.status == "active",
                                          Connection.initial_load_completed.is_(True)).all())
    modes = modes_of(db, loaded)
    done = [c for c in loaded if modes[c.connection_id] == ONCE]
    for gone in set(waiting) - {c.connection_id for c in done}:
        del waiting[gone]
    if not done:
        return
    with redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=10) as client:
        for connection in done:
            keys = [prefix + str(connection.connection_id) for prefix, _ in LANES]
            last = waiting.setdefault(connection.connection_id, {k: _last(client, k) for k in keys})
            if all(_is_read(client, key, upto) for key, upto in last.items()):
                _complete(db, connection)
                waiting.pop(connection.connection_id)


def _last(client: redis.Redis, stream: str) -> str:
    return client.xinfo_stream(stream)["last-generated-id"] if client.exists(stream) else "0-0"


def _place(entry: str) -> tuple:
    ms, _, count = entry.partition("-")
    return int(ms), int(count or 0)


def _is_read(client: redis.Redis, stream: str, upto: str) -> bool:
    """Whether every reader has stored all messages up to this one at the destination."""
    if not client.xlen(stream):
        return True
    groups = client.xinfo_groups(stream)
    for group in groups:
        if _place(group["last-delivered-id"]) < _place(upto):
            return False
        pending = client.xpending(stream, group["name"])
        if pending["pending"] and _place(pending["min"]) <= _place(upto):
            return False
    return bool(groups)


def _complete(db: Session, connection: Connection) -> None:
    row = (db.query(Connection).filter(Connection.connection_id == connection.connection_id)
           .populate_existing().with_for_update(skip_locked=True).first())
    if row is None or row.status != "active" or not row.initial_load_completed:
        db.rollback()  # paused, or asked to load again, in the meantime
        return
    row.status = COMPLETED
    save(db, row, {"copy_mode": ONCE, "last_copy_at": _now()}, None)
    db.commit()
    log.info("connection %s: every row is copied", row.connection_id)


# --- what the workers are told -----------------------------------------------------------------------

def followed(db: Session, source_ids: Iterable[UUID]) -> Set[UUID]:
    """The sources of which some active connection needs the changes. The others are read without their log."""
    active = _active(db, source_ids)
    modes = modes_of(db, active)
    return {c.source_id for c in active if modes[c.connection_id] != ONCE}


def without_first_copy(db: Session, source_ids: Iterable[UUID]) -> Dict[UUID, List[str]]:
    active = _active(db, source_ids)
    modes, out = modes_of(db, active), {}
    for connection in active:
        if modes[connection.connection_id] == CHANGES:
            out.setdefault(connection.source_id, []).append(str(connection.connection_id))
    return out


def _active(db: Session, source_ids: Iterable[UUID]) -> List[Connection]:
    return (db.query(Connection).filter(Connection.source_id.in_(list(source_ids)), Connection.is_deleted.is_(False),
                                        Connection.status == "active").order_by(Connection.connection_id).all())
