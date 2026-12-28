"""Every copy this product ever made of a table, also after its connection is gone.

Streams are deleted, renamed and switched off, but what they loaded stays where it is. An erasure has to know
these copies: ``remember`` writes them down every minute, and of one connection each time its writer asks whom to keep out,
which it does before it writes anything.
"""
from __future__ import annotations

import time
from datetime import datetime
from typing import Any, Dict, Iterable, Iterator, List, NamedTuple, Optional, Set, Tuple
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.platform import LakeTableStat, TableSchema
from app.models.source_destination import Destination
from app.services.platform import privacy_events, privacy_tables
from app.services.platform.privacy import now, owned
from app.services.platform.privacy_models import KnownCopy

EVERY_SECONDS = 60.0
_last = float("-inf")


class StillFilled(Exception):
    """The copy is written to, so nobody can say that it is gone."""


def remember_due(db: Session) -> int:
    """For the round of the privacy module."""
    global _last
    if time.monotonic() - _last < EVERY_SECONDS:
        return 0
    changed = remember(db)
    db.commit()
    _last = time.monotonic()
    return changed


def remember(db: Session, *bank: Optional[UUID], connection: Optional[Connection] = None) -> int:
    """Write down the copies that exist now: of one customer, of one connection, or all. Joins the caller's transaction."""
    streams = db.query(Stream, Connection, Destination)
    known = db.query(KnownCopy)
    if bank:
        streams, known = owned(streams, Connection, bank[0]), owned(known, KnownCopy, bank[0])
    if connection is not None:
        streams = streams.filter(Connection.connection_id == connection.connection_id)
        known = known.filter(KnownCopy.destination_id == connection.destination_id)
    have = {(k.destination_id, k.table_ref): k for k in known}
    registered: Set[Tuple[UUID, str, str]] = set()
    measured: Set[Tuple[Optional[UUID], str]] = set()
    if connection is None:  # its writer is at work, so what it fills is known without them
        registered.update(db.query(TableSchema.connection_id, TableSchema.source_schema, TableSchema.source_table).distinct().tuples())
        measured.update(db.query(LakeTableStat.destination_id, LakeTableStat.table_ref).tuples())
    changed = 0
    rows = (streams.join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id).all())
    fillers: Dict[Tuple[UUID, str], Set[UUID]] = {}
    copies = list(_copies(db, rows))
    for c in copies:
        if c.filled:
            fillers.setdefault((c.dest.destination_id, c.ref), set()).add(c.conn.connection_id)
    # What is filled now comes last, so that it describes a table that several streams filled.
    for conn, dest, ref, facts, filled, sent in sorted(copies, key=lambda c: c.filled):
        loaded = filled or sent or (conn.connection_id, facts["source_schema"], facts["source_table"]) in registered or (dest.destination_id, ref) in measured
        row = have.get((dest.destination_id, ref))
        if not loaded or (row is not None and not filled):
            continue
        if row is not None and not row.gone_at and row.connection_id != conn.connection_id and (
                connection is not None or row.connection_id in fillers[dest.destination_id, ref]):
            continue  # several connections fill it, and one of them already describes it
        if row is None:
            # Two writers of one table may ask at the same moment.
            db.execute(insert(KnownCopy).values(bank_id=conn.bank_id, destination_id=dest.destination_id, table_ref=ref, facts=facts,
                                                connection_id=conn.connection_id, seen_at=now()).on_conflict_do_nothing(constraint="uq_known_copies"))
            have[dest.destination_id, ref] = db.query(KnownCopy).filter_by(destination_id=dest.destination_id, table_ref=ref).one()
        elif row.facts != facts or row.connection_id != conn.connection_id or row.gone_at:
            row.facts, row.connection_id, row.seen_at = facts, conn.connection_id, now()
            row.gone_by = row.gone_at = row.gone_note = None  # it is filled again
        else:
            continue
        changed += 1
    db.flush()
    return changed


class _Copy(NamedTuple):
    conn: Connection
    dest: Destination
    ref: str
    facts: Dict[str, Any]
    filled: bool  # now
    sent: bool  # rows were sent to it, or are about to be


def _copies(db: Session, rows: Iterable[Tuple[Stream, Connection, Destination]]) -> Iterator[_Copy]:
    """The table of each stream, and those that its events went to when it is an outbox."""
    outboxes = privacy_events.of(db, [stream.stream_id for stream, _, _ in rows])
    for stream, conn, dest in rows:
        filled, schema = _filled(stream, conn, dest), privacy_tables.target_schema(stream, dest)
        facts = {"schema": schema, "table": stream.destination_table_name or stream.source_table_name,
                 "keys": privacy_tables.keys_of(stream.primary_keys) or ["id"], "steps": privacy_tables.steps_of(stream),
                 "source_schema": stream.source_schema_name or "", "source_table": stream.source_table_name}
        yield _Copy(conn, dest, privacy_tables.stream_target(stream, dest), facts, filled, bool(stream.is_enabled and conn.initial_load_started_at is not None))
        outbox = outboxes.get(stream.stream_id)
        for name in outbox.tables if outbox else ():
            events = {**facts, "table": name, "steps": [], "source_table": privacy_events.source_name(stream.source_table_name, name)}
            yield _Copy(conn, dest, f"{schema}.{name}".lower(), events, filled and outbox.on, True)


def _filled(stream: Stream, conn: Connection, dest: Destination) -> bool:
    return bool(stream.is_enabled) and not conn.is_deleted and not dest.is_deleted and conn.status != "draft"


def of(db: Session, bank_id: Optional[UUID], destination_id: UUID, table_ref: str) -> Optional[KnownCopy]:
    return owned(db.query(KnownCopy), KnownCopy, bank_id).filter(
        KnownCopy.destination_id == destination_id, KnownCopy.table_ref == table_ref).first()


def say_gone(db: Session, row: KnownCopy, user_id: UUID, note: Optional[str]) -> None:
    """A person says that this copy does not exist any more. From then on no erasure looks for it."""
    table = privacy_tables.survey(db, row.bank_id).get(row.table_ref)
    if table and any(f.destination_id == row.destination_id for f in table.feeds):
        raise StillFilled("A connection still writes this table there. Delete the connection or switch the table off first")
    row.gone_by, row.gone_at, row.gone_note = user_id, now(), (note or "").strip() or None


def said_gone(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """For the certificate."""
    rows = (owned(db.query(KnownCopy, Destination.destination_name), KnownCopy, bank_id)
            .outerjoin(Destination, Destination.destination_id == KnownCopy.destination_id)
            .filter(KnownCopy.gone_at.isnot(None)).order_by(KnownCopy.table_ref, KnownCopy.known_copy_id))
    return [{"table_ref": k.table_ref, "destination_id": str(k.destination_id), "destination": name, "said_by": str(k.gone_by),
             "said_at": _text(k.gone_at), "note": k.gone_note} for k, name in rows]


def _text(at: Optional[datetime]) -> Optional[str]:
    return at.isoformat() if at else None
