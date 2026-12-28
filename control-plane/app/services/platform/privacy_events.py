"""Tables that are filled from an outbox: one per kind of event, made while events arrive, and none of them a stream.

The capture module notes each one before its first event is sent (``capture_outbox_tables``). For an erasure each is a table
of its own, with a person key of its own, because its columns are the fields of the events. The capture worker registers
these columns under ``<outbox table>:<event table>``.
"""
from __future__ import annotations

from importlib.util import find_spec
from typing import Dict, Iterable, List, NamedTuple
from uuid import UUID

from sqlalchemy.orm import Session

SOURCE, EVENTS = "source", "events"  # Feed.outbox: the table that is read as events, and a table that they go to
NOT_COMPARED = ("This table belongs to an outbox. Each event goes to the table of its kind and stays there when the application empties the "
                "outbox, so no table at the source has the same rows")


class Outbox(NamedTuple):
    on: bool  # False: it is copied as a table again, and the event tables only stay
    tables: List[str]


def source_name(source_table: str, name: str) -> str:
    return f"{source_table}:{name}"


def of(db: Session, stream_ids: Iterable[UUID]) -> Dict[UUID, Outbox]:
    if find_spec("app.models.capture_outbox") is None:  # a version without outbox tables
        return {}
    from app.models.capture_outbox import CaptureOutbox, CaptureOutboxTable
    wanted = set(stream_ids)
    on = {s for (s,) in db.query(CaptureOutbox.stream_id) if s in wanted}
    tables: Dict[UUID, List[str]] = {s: [] for s in on}
    for stream_id, name in db.query(CaptureOutboxTable.stream_id, CaptureOutboxTable.table_name).order_by(CaptureOutboxTable.table_name):
        if stream_id in wanted:
            tables.setdefault(stream_id, []).append(name)
    return {s: Outbox(s in on, names) for s, names in tables.items()}
