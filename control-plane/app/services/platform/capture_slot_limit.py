"""Gives up the replication slot of a source before the customer's disk is full. Off unless a limit is set.

First its connections are paused, so that nothing makes the slot anew. Then the slot is dropped.
The next resume loads every table again: the worker is told when its slot was dropped.
"""
from __future__ import annotations

import logging
from datetime import datetime, timezone
from typing import List
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.capture import DROPPING, CaptureSlot
from app.models.capture_choices import CaptureSourceSettings
from app.models.connection import Connection
from app.models.source_destination import Source
from app.services.platform import capture_server as server, capture_slots as slots

log = logging.getLogger(__name__)

GIVEN_UP = "replication_slot_given_up"


def limited(db: Session) -> List[UUID]:
    return [s for (s,) in db.query(CaptureSourceSettings.source_id).filter(CaptureSourceSettings.slot_limit_bytes.isnot(None))]


def enforce(db: Session, source_id: UUID) -> None:
    """Call after ``slots.measure``, which has just read how much log is held."""
    source = (db.query(Source).filter(Source.source_id == source_id).populate_existing().with_for_update(skip_locked=True).first())
    if source is None:
        return
    settings = db.get(CaptureSourceSettings, source_id)
    limit = settings.slot_limit_bytes if settings else None
    for row in db.query(CaptureSlot).filter(CaptureSlot.source_id == source_id, CaptureSlot.status != DROPPING):
        if row.given_up_at is not None and _is_gone(row):
            if row.held_bytes is not None:  # a new slot is there: the source is read again
                row.given_up_at = None
                slots._close(db, row, "given_up_alert_id", "The source is read again, and its tables are loaded again")
        elif row.given_up_at is not None or (limit and (row.held_bytes or 0) > limit):
            _give_up(db, source, row, limit)
    db.commit()


def _is_gone(row: CaptureSlot) -> bool:
    return row.dropped_at is not None and row.dropped_at >= row.given_up_at


def _give_up(db: Session, source: Source, row: CaptureSlot, limit: int) -> None:
    if row.given_up_at is None:
        row.given_up_at = datetime.now(timezone.utc)
        running = db.query(Connection).filter(Connection.source_id == source.source_id, Connection.is_deleted.is_(False), Connection.status == "active")
        for connection in running:
            connection.status = "paused"
        slots._raise(
            db, source, row, "given_up_alert_id", GIVEN_UP, "critical", f"{source.source_name} is no longer followed, to protect its disk",
            f"The server {source.host} kept {slots._size(row.held_bytes)} of log for us, more than the limit of {slots._size(limit)} set for this source. "
            "Its log was given up and its connections are paused. Find out why it was not read (paused, stopped, or too slow), then resume them: "
            "all tables are loaded again. Connections that copy only changes miss what changed until then.",
            {"held_bytes": row.held_bytes, "limit_bytes": limit})
        log.warning("source %s: slot %s is given up, it holds %s bytes", source.source_id, row.slot_name, row.held_bytes)
    slot = next(s for s in server.slots_of(source.source_id) if s.name == row.slot_name)
    try:
        with server.connect(source) as conn:
            state = server.read(conn, [slot.name]).get(slot.name)
            if state is not None:
                server.stop_reader(conn, state)
                server.drop_slot(conn, slot, server.read(conn, [slot.name]).get(slot.name, state))
    except Exception as exc:  # tried again with the next look, a minute later
        row.last_error = f"The slot could not be dropped: {str(exc).strip()}"[:2000]
        return
    row.dropped_at, row.expected, row.last_error = datetime.now(timezone.utc), True, None
    row.held_bytes, row.is_active, row.wal_status = None, None, None
    slots._close(db, row, "log_alert_id", "The slot was given up")
