"""Drops the replication slots of removed PostgreSQL sources, and watches how much log each slot holds.

A slot makes the customer's server keep its log until a worker has read it. Nobody reads it
once the source is gone, so the log grows until the disk is full. Dropping a slot that is still
wanted loses changes, so ``is_wanted`` is asked again, under a lock, right before every drop.
"""
from __future__ import annotations

import logging
import os
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import and_, exists, func, or_
from sqlalchemy.orm import Session

from app.models.capture import DROPPED, DROPPING, WATCHED, CaptureSlot
from app.models.connection import Connection
from app.models.connector import ConnectorDefinition
from app.models.source_destination import Source
from app.models.system import Alert
from app.services.platform import capture_server as server

log = logging.getLogger(__name__)

POSTGRES = ("postgres", "postgresql")
GB = 1024 ** 3
LIMIT_BYTES = int(float(os.environ.get("SLOT_HELD_LOG_ALERT_GB", "10")) * GB)

FIRST_TRY = timedelta(seconds=60)     # the workers notice within this time that the source is gone
CHECK_AGAIN = timedelta(minutes=10)   # a worker with an old assignment may have made the slot anew
LONGEST_WAIT = timedelta(hours=1)
NEVER_SEEN_WAIT = timedelta(days=1)
NEVER_SEEN_TRIES = 30
TRIES_BEFORE_ALERT = 3

DROP_FAILED = "replication_slot_not_dropped"
LOG_HELD = "replication_slot_holds_log"
SPILLED = "source_large_transaction"


def _now() -> datetime:
    return datetime.now(timezone.utc)


def is_postgres(source: Source) -> bool:
    definition = source.connector_definition
    return definition is not None and (definition.connector_type or "").lower() in POSTGRES


def _needs_log(db: Session, source_id: UUID) -> bool:
    from app.services.platform import capture_modes  # it needs this module, too

    connections = db.query(Connection).filter(
        Connection.source_id == source_id, Connection.is_deleted.is_(False),
        or_(Connection.status.is_(None), Connection.status != "draft")).all()
    return any(mode != capture_modes.ONCE for mode in capture_modes.modes_of(db, connections).values())


def is_wanted(db: Session, source: Source) -> bool:
    """Whether a connection needs the slot, now or after a pause. A draft has never read anything, and
    one that copies once reads the tables only."""
    return not source.is_deleted and _needs_log(db, source.source_id)


def _rows(db: Session, source_id: UUID) -> Dict[str, CaptureSlot]:
    return {r.slot_name: r for r in db.query(CaptureSlot).filter(CaptureSlot.source_id == source_id)}


def _new_row(db: Session, source: Source, name: str) -> CaptureSlot:
    row = CaptureSlot(source_id=source.source_id, slot_name=name, bank_id=source.bank_id,
                      sub_tenant_id=source.sub_tenant_id, status=WATCHED, expected=False, attempts=0)
    db.add(row)
    return row


def request_drop(db: Session, source: Source, was_read: bool = False) -> None:
    """Record that the slots must go. Part of the caller's transaction; ``clean_up`` does the work."""
    if not is_postgres(source):
        return
    rows = _rows(db, source.source_id)
    for slot in server.slots_of(source.source_id):
        row = rows.get(slot.name) or _new_row(db, source, slot.name)
        row.expected = row.expected or was_read
        if row.status != DROPPING:
            row.status, row.attempts, row.last_error = DROPPING, 0, None
            row.drop_requested_at, row.next_try_at = _now(), _now() + FIRST_TRY


def connection_changed(db: Session, connection: Connection) -> None:
    """Call before the commit, after a connection that was not a draft is marked as deleted or stops following changes."""
    db.flush()
    source = db.get(Source, connection.source_id)
    if source is not None and not is_wanted(db, source):
        request_drop(db, source, was_read=True)


def request_forgotten(db: Session) -> None:
    """Find sources that lost their last connection without ``request_drop``, such as those
    removed before this table existed."""
    has_connection = exists().where(and_(Connection.source_id == Source.source_id, Connection.is_deleted.is_(False)))
    handled = (db.query(func.count(CaptureSlot.capture_slot_id))
               .filter(CaptureSlot.source_id == Source.source_id, CaptureSlot.status.in_((DROPPING, DROPPED)))
               .correlate(Source).scalar_subquery())
    ever_connected = exists().where(Connection.source_id == Source.source_id)
    sources = (db.query(Source)
               .join(ConnectorDefinition, ConnectorDefinition.connector_id == Source.connector_definition_id)
               .filter(func.lower(ConnectorDefinition.connector_type).in_(POSTGRES), ever_connected,
                       or_(Source.is_deleted.is_(True), ~has_connection), handled < 2))
    for source in sources.limit(100):
        request_drop(db, source)
    db.commit()


def due_for_drop(db: Session) -> List[UUID]:
    found = db.query(CaptureSlot.source_id).filter(CaptureSlot.status == DROPPING, CaptureSlot.next_try_at <= _now())
    return [source_id for (source_id,) in found.distinct()]


def sources_to_measure(db: Session) -> List[UUID]:
    found = (db.query(Source.source_id)
             .join(ConnectorDefinition, ConnectorDefinition.connector_id == Source.connector_definition_id)
             .join(Connection, Connection.source_id == Source.source_id)
             .filter(func.lower(ConnectorDefinition.connector_type).in_(POSTGRES), Source.is_deleted.is_(False),
                     Connection.is_deleted.is_(False),
                     or_(Connection.status.is_(None), Connection.status != "draft")))
    return [source_id for (source_id,) in found.distinct()]


def clean_up(db: Session, source_id: UUID) -> None:
    """Drop the slots of one source, or note why that failed and when to try again."""
    source = db.get(Source, source_id)
    if source is None or is_wanted(db, source):
        _keep(db, source_id)
        return
    slots = {s.name: s for s in server.slots_of(source_id)}
    handled = set()
    try:
        with server.connect(source) as conn:
            found = server.read(conn, list(slots))
            # Only now, so that the lock is short. It holds back a new connection to this
            # source, because that needs the row for its foreign key.
            source = (db.query(Source).filter(Source.source_id == source_id)
                      .populate_existing().with_for_update(skip_locked=True).first())
            if source is None:
                return  # another control plane is doing it
            if is_wanted(db, source):
                _keep(db, source_id)
                return
            for name, row in _due(db, source_id).items():
                handled.add(name)
                try:
                    _drop(db, conn, row, slots[name], found.get(name))
                except Exception as exc:  # one slot must not keep the other
                    _failed(db, source, row, slots[name], exc)
            db.commit()
    except Exception as exc:
        if source is None:
            return
        for name, row in _due(db, source_id).items():
            if name not in handled:
                _failed(db, source, row, slots[name], exc)
        db.commit()


def _due(db: Session, source_id: UUID) -> Dict[str, CaptureSlot]:
    now = _now()
    return {n: r for n, r in _rows(db, source_id).items()
            if r.status == DROPPING and (r.next_try_at is None or r.next_try_at <= now)}


def _keep(db: Session, source_id: UUID) -> None:
    for row in _rows(db, source_id).values():
        if row.status == DROPPING:
            row.status, row.drop_requested_at, row.next_try_at, row.attempts, row.last_error = WATCHED, None, None, 0, None
            _close(db, row, "drop_alert_id", "The source is used again, so the slot stays")
    db.commit()


def _is_dropped(row: CaptureSlot) -> bool:
    return row.dropped_at is not None and row.dropped_at >= row.drop_requested_at


def _drop(db: Session, conn: Any, row: CaptureSlot, slot: server.SlotName, state: Optional[server.SlotState]) -> None:
    if state is not None and state.plugin != slot.plugin:
        _finish(db, row, f"A slot with this name uses {state.plugin or 'no plugin'}, so it is not ours and stays")
        return
    if state is not None:
        _note(row, state)
        server.drop_slot(conn, slot, state)
        log.info("dropped replication slot %s", slot.name)
        row.dropped_at, row.held_bytes, row.is_active, row.wal_status = _now(), None, False, None
        _close(db, row, "log_alert_id", "The slot was dropped")
    elif (row.expected or row.seen_at) and not _is_dropped(row):
        # Gone without us: dropped by hand, or by a run that ended before it could write it down.
        row.dropped_at = _now()
    server.drop_publication(conn, slot)
    if state is None:
        _finish(db, row, None)
    else:
        row.attempts, row.last_error, row.next_try_at = 0, None, _now() + CHECK_AGAIN
        _close(db, row, "drop_alert_id", "The slot was dropped")


def _finish(db: Session, row: CaptureSlot, remark: Optional[str]) -> None:
    row.status, row.next_try_at, row.last_error = DROPPED, None, remark
    row.held_bytes, row.is_active, row.wal_status = None, None, None
    _close(db, row, "drop_alert_id", remark or "The slot is gone")
    _close(db, row, "log_alert_id", remark or "The slot is gone")


def _failed(db: Session, source: Source, row: CaptureSlot, slot: server.SlotName, exc: Exception) -> None:
    row.attempts += 1
    row.last_error = str(exc).strip()[:2000]
    may_exist = row.expected or row.seen_at is not None
    log.warning("source %s: could not remove %s (try %d): %s", source.source_id, slot.name, row.attempts, row.last_error)
    if not may_exist:
        row.next_try_at = _now() + NEVER_SEEN_WAIT
        if row.attempts >= NEVER_SEEN_TRIES:
            _finish(db, row, f"Never seen on the server, and not checked: {row.last_error}")
        return
    row.next_try_at = _now() + min(FIRST_TRY * 2 ** min(row.attempts - 1, 10), LONGEST_WAIT)
    if row.attempts < TRIES_BEFORE_ALERT:
        return
    by_hand = server.sql_by_hand(source, slot)
    if isinstance(exc, server.PublicationLeft):
        severity, title = "info", f"Publication {slot.name} could not be removed"
        text = (f"The replication slot of the removed source {source.source_name} is gone. Its publication is still on "
                f"the server {source.host}: {row.last_error}. It holds back no log.")
    else:
        severity = "critical" if (row.held_bytes or 0) > LIMIT_BYTES else "warning"
        title = f"Replication slot {slot.name} could not be removed"
        held = f" At the last check it held back {_size(row.held_bytes)}." if row.held_bytes else ""
        text = (f"The source {source.source_name} is no longer used, but its replication slot is still on the server "
                f"{source.host}: {row.last_error}. The server keeps its log for this slot, and its disk can fill up.{held}")
    _raise(db, source, row, "drop_alert_id", DROP_FAILED, severity, title,
           f"{text}\nWe keep trying. To remove it by hand:\n{by_hand}",
           {"attempts": row.attempts, "held_bytes": row.held_bytes, "sql": by_hand})


def measure(db: Session, source_id: UUID) -> None:
    """Read how much log the slots of a source in use hold back, and warn over the limit."""
    source = db.get(Source, source_id)
    if source is None:
        return
    for row in _rows(db, source_id).values():
        if row.status == DROPPED:
            row.status = WATCHED
    db.commit()
    from app.services.platform import capture_source_settings  # it needs this module, too

    slots = {s.name: s for s in server.slots_of(source_id)}
    warn_over = capture_source_settings.of(db, source_id).spill_alert_bytes
    try:
        with server.connect(source) as conn:
            found = server.read(conn, list(slots))
            spilled = server.spilled(conn, list(slots)) if warn_over else None
    except Exception as exc:
        for row in _rows(db, source_id).values():
            row.last_error = f"The log could not be measured: {str(exc).strip()}"[:2000]
        db.commit()
        return
    rows = _rows(db, source_id)
    for name, slot in slots.items():
        state, row = found.get(name), rows.get(name)
        if state is not None and state.plugin == slot.plugin:
            row = row or _new_row(db, source, name)
            _note(row, state)
            row.last_error = None
            _judge(db, source, row, slot)
        elif row is not None:
            row.held_bytes, row.is_active, row.wal_status, row.last_error = None, None, None, None
            _close(db, row, "log_alert_id", "The slot no longer exists")
    for name, row in _rows(db, source_id).items():
        _judge_spill(db, source, row, None if spilled is None else spilled.get(name), warn_over)
    db.commit()


def _note(row: CaptureSlot, state: server.SlotState) -> None:
    row.seen_at = row.measured_at = _now()
    row.held_bytes, row.is_active, row.wal_status = state.held_bytes, state.is_active, state.wal_status


def _judge(db: Session, source: Source, row: CaptureSlot, slot: server.SlotName) -> None:
    held, lost = row.held_bytes or 0, row.wal_status == "lost"
    if held <= LIMIT_BYTES and not lost and row.wal_status != "unreserved":
        if held < LIMIT_BYTES * 0.8:  # not at the limit itself, or the alert would come and go
            _close(db, row, "log_alert_id", "The server holds back little log again")
        return
    by_hand = server.sql_by_hand(source, slot)
    if lost:
        text = ("The server has thrown away log this slot still needed (max_slot_wal_keep_size), so changes are lost. "
                "The source has to be loaded again.")
    else:
        paused = not db.query(Connection.connection_id).filter(
            Connection.source_id == source.source_id, Connection.is_deleted.is_(False), Connection.status == "active").first()
        reason = ("No connection of this source is active. Resume one, or delete them if they are no longer needed."
                  if paused else "A worker reads it, but too slowly or it is stuck." if row.is_active
                  else "No worker is reading it. Check that capture runs and can reach the server.")
        text = f"The server {source.host} keeps {_size(held)} of log for this slot, and its disk can fill up. {reason}"
        if row.wal_status == "unreserved":
            text += " It is about to delete log that is still needed, which would lose changes."
    _raise(
        db, source, row, "log_alert_id", LOG_HELD,
        "critical" if lost or row.wal_status == "unreserved" or held > 5 * LIMIT_BYTES else "warning",
        f"Replication slot {slot.name} holds back log",
        f"{text}\nOnly if the disk is about to fill up: this removes the slot, and the source must then be loaded again:\n{by_hand}",
        {"held_bytes": row.held_bytes, "limit_bytes": LIMIT_BYTES, "wal_status": row.wal_status, "sql": by_hand},
    )


def _judge_spill(db: Session, source: Source, row: CaptureSlot, total: Optional[int], warn_over: Optional[int]) -> None:
    """``total`` only grows, so what counts is what came since the last look. A warning stays open until a
    person closes it: the large transaction has happened."""
    before, row.spill_bytes = row.spill_bytes, total
    if not warn_over or total is None or before is None:
        return
    new = total - before if total >= before else total  # the server's counters were reset
    if new == 0:
        alert = db.get(Alert, row.spill_alert_id) if row.spill_alert_id else None
        if alert is not None and alert.resolved:
            row.spill_alert_id = None  # the next large transaction warns again
    elif new > warn_over:
        _raise(db, source, row, "spill_alert_id", SPILLED, "warning", "Large transactions on the source",
               f"Since the last look the server {source.host} wrote {_size(new)} of changes to disk to read them, because single "
               "transactions were larger than logical_decoding_work_mem. Their changes arrive only after the commit, all at once, "
               "and the files need disk on the source. Split large jobs into smaller transactions, or raise logical_decoding_work_mem.",
               {"spilled_bytes": new, "warn_over_bytes": warn_over})


def _raise(db: Session, source: Source, row: CaptureSlot, column: str, kind: str, severity: str, title: str,
           message: str, context: Dict[str, Any]) -> None:
    """Open an alert, or update the open one. One that a person resolved stays closed until the problem has ended."""
    alert_id = getattr(row, column)
    alert = db.get(Alert, alert_id) if alert_id else None
    if alert is not None and alert.resolved:
        return
    if alert is None:
        latest = (db.query(Connection.connection_id).filter(Connection.source_id == source.source_id)
                  .order_by(Connection.is_deleted, Connection.created_at.desc()).first())
        alert = Alert(connection_id=latest[0] if latest else None, bank_id=source.bank_id,
                      sub_tenant_id=source.sub_tenant_id, alert_type=kind, resolved=False)
        db.add(alert)
    alert.severity, alert.title, alert.message = severity, title[:500], message
    alert.alert_context = {"source_id": str(source.source_id), "slot_name": row.slot_name, **context}
    db.flush()
    setattr(row, column, alert.alert_id)


def _close(db: Session, row: CaptureSlot, column: str, remark: str) -> None:
    alert_id = getattr(row, column)
    if alert_id is None:
        return
    alert = db.get(Alert, alert_id)
    if alert is not None and not alert.resolved:
        alert.resolved, alert.resolved_at, alert.resolution_notes = True, _now(), remark
    setattr(row, column, None)


def _size(count: Optional[int]) -> str:
    return f"{(count or 0) / GB:.1f} GB"
