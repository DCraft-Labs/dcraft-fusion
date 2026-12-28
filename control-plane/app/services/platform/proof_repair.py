"""Sends single rows of a source to one copy again, through the stream that its changes come through.

Never under a legal hold, never while a change of the table waits for a person's decision, and a
person who was erased is only ever removed, whatever the source still has.

The writer treats such a row like a change of the source: transform steps, erased people and the
rules of the destination all apply. Its position is taken before the row is read, so a change that
happens meanwhile wins. A writer that goes by the order of the stream alone can still see the two
the wrong way round; the comparison afterwards finds that and sends the row once more.
"""
from __future__ import annotations

import json
from datetime import datetime, timezone
from decimal import Decimal, InvalidOperation
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.platform import LegalHold, PlatformJob, SuppressedPerson
from app.models.source_destination import Destination, Source
from app.services.platform import capture_columns, capture_holds, privacy_events, privacy_proof, proof_rows, proof_stream
from app.services.platform.privacy import now, owned, person_hash
from app.services.platform.privacy_proof import CannotProve
from app.services.platform.privacy_tables import keys_of, steps_of, survey, target_schema
from app.services.platform.upkeep_dead_letters import _redis

MOST_BYTES = 2_000_000  # in one message


def _held(db: Session, conn: Connection, table_ref: str) -> None:
    """A hold of one person counts for the whole table: a row that is only in the copy cannot be asked whose it is."""
    at = now()
    if (owned(db.query(LegalHold.legal_hold_id), LegalHold, conn.bank_id)
            .filter(LegalHold.released_at.is_(None), LegalHold.starts_at <= at, or_(LegalHold.ends_at.is_(None), LegalHold.ends_at > at),
                    or_(LegalHold.table_ref.is_(None), LegalHold.table_ref == table_ref)).first()):
        raise CannotProve("A legal hold covers this table, so none of its rows may be replaced or removed")
    if capture_holds.waiting(db, conn.connection_id):
        raise CannotProve("The connection waits until somebody decides about a change of its source, so no rows are loaded again")


def check(db: Session, connection_id: UUID, table_ref: str) -> None:
    conn = db.get(Connection, connection_id)
    dest = db.get(Destination, conn.destination_id)
    _held(db, conn, table_ref)
    if conn.status != "active":
        raise CannotProve("Rows can only be loaded again while the connection is running")
    if not proof_stream.has_stream(dest):
        raise CannotProve("The writer of this destination is an older one that takes no single rows. Load the table again instead")
    if privacy_proof.kind_of(dest) in privacy_proof.VECTORS:
        raise CannotProve("Single documents of a vector store cannot be loaded again, because the store has no keys. Load the table again instead")


def send(db: Session, job: PlatformJob, rows: List[Dict[str, Any]], keys: List[str], binary: List[str], epoch: int, pos: List[int]) -> Tuple[str, int]:
    """Returns the last message in the stream and how many rows were sent."""
    if not (job.payload or {}).get("repair"):
        raise CannotProve("This comparison was not asked to load rows again")
    check(db, job.connection_id, job.table_ref)
    conn, stream, dest = privacy_proof.stream_of(db, job)
    if (outbox := privacy_events.of(db, [stream.stream_id]).get(stream.stream_id)) and outbox.on:  # since the comparison began
        raise CannotProve(privacy_events.NOT_COMPARED)
    if proof_stream.loading(db, conn, stream):
        raise CannotProve("The table is being loaded, which brings every row anyway")
    source, schema = db.get(Source, conn.source_id), privacy_proof.newest_schema(db, conn.connection_id, stream)
    if schema is None:
        raise CannotProve("The source reader has not described this table yet")
    prefix, active = proof_stream.lane(dest)
    with _redis() as client:
        at = proof_stream.sent(client, dest, conn.connection_id)  # before the rows are read
        if at is None:
            raise CannotProve("The source reader has not sent anything for this connection lately, so it is not known where in its changes these rows belong")
        if epoch and epoch != at.epoch:
            raise CannotProve("The source reader has just started over. Compare again later")
        chosen = capture_columns.of_table(db, conn.connection_id, stream.source_schema_name or "", stream.source_table_name)
        events = _events(source, stream, rows, keys, binary, pos, at)
        events = [_as_sent(e, chosen) for e in _without_erased(db, job, chosen, events)]
        primary = schema.primary_keys or keys_of(stream.primary_keys) or keys
        head = {"format": 2, "type": "cdc_transform", "connection_id": str(conn.connection_id),
                "source_schema": stream.source_schema_name or "", "source_table": stream.source_table_name,
                "dest_schema": target_schema(stream, dest), "dest_table": stream.destination_table_name or stream.source_table_name,
                "primary_keys": primary, "schema_id": schema.schema_id, "epoch": at.epoch, "safe_pos": at.safe_pos, "snapshot": False,
                "transform_steps": steps_of(stream)}
        entry = ""
        for part in _parts(events):
            with client.pipeline(transaction=True) as pipe:
                pipe.xadd(prefix + str(conn.connection_id), {"task": json.dumps({**head, "events": part}, ensure_ascii=False)})
                pipe.sadd(active, str(conn.connection_id))
                entry = pipe.execute()[0]
    return entry, len(events)


def _events(source: Source, stream: Any, rows: List[Dict[str, Any]], keys: List[str], binary: List[str], pos: List[int],
            at: proof_stream.Mark) -> List[Dict[str, Any]]:
    ts = int(datetime.now(timezone.utc).timestamp() * 1000)
    out = [{"op": "DELETE", "pk": r["key"], "pos": pos, "ts": ts} for r in rows if r.get("delete")]
    rest = [r for r in rows if not r.get("delete")]
    if privacy_proof._engine(source) == privacy_proof.CONNECT:
        return out + [{"op": "UPDATE", "pk": r["key"], "pos": pos, "ts": ts, "after": r["row"]} for r in rest if r.get("row")]
    # These rows are read now, after the newest message, so they are at least as new as its position.
    found = proof_rows.read(source, stream.source_schema_name or "", stream.source_table_name, keys, [r["look"] for r in rest], set(binary))
    newest = max(list(pos), list(at.safe_pos))
    out += [{"op": "UPDATE", "pk": {k: row[k] for k in keys}, "pos": newest, "ts": ts, "after": row} for row in found]
    return out


def _without_erased(db: Session, job: PlatformJob, chosen: Any, events: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    """Somebody may have been erased since the comparison began. The writers look too; this does not count on them."""
    gone = {p for (p,) in owned(db.query(SuppressedPerson.person_hash), SuppressedPerson, job.bank_id)
            .filter(SuppressedPerson.table_ref == job.table_ref, SuppressedPerson.released_at.is_(None))}
    if not gone:
        return events
    table = survey(db, job.bank_id).get(job.table_ref)
    feed = next((f for f in table.feeds if f.connection_id == job.connection_id), None) if table else None
    field = capture_columns.source_of(chosen, feed.person_field) if feed and feed.person_field else None
    if field is None:
        raise CannotProve("People were erased from this table, but its person key can no longer be read at the source")
    out = []
    for e in events:
        if e["op"] != "DELETE":
            name = next((n for n in e["after"] if n.lower() == field.lower()), None)
            if name is None and privacy_proof._engine(db.get(Source, db.get(Connection, job.connection_id).source_id)) != "mongodb":
                raise CannotProve("People were erased from this table, but the source has no such person column")
            value = e["after"].get(name) if name else None
            if value is not None and any(person_hash(v) in gone for v in _spellings(value)):
                e = {k: v for k, v in e.items() if k != "after"} | {"op": "DELETE"}
        out.append(e)
    return out


def _spellings(value: Any) -> List[str]:
    """A number can be written in several ways, and a copy may have been erased by any of them."""
    text = str(value)
    out = [text]
    try:
        number = Decimal(text)
        if number.is_finite():
            out += [format(number.normalize(), "f"), format(number, "f")]
    except InvalidOperation:
        pass
    return out


def _as_sent(event: Dict[str, Any], chosen: Any) -> Dict[str, Any]:
    """Columns that the connection leaves out are not sent, renamed ones get their new name."""
    if chosen is None or "after" not in event:
        return event
    after = {chosen.renames.get(n, n): v for n, v in event["after"].items() if chosen.columns is None or n in chosen.columns}
    taken = {n.lower() for n in after}
    after.update({c["name"]: None for c in chosen.emptied if c["name"].lower() not in taken})
    return {**event, "after": after}


def _parts(events: List[Dict[str, Any]]) -> List[List[Dict[str, Any]]]:
    out: List[List[Dict[str, Any]]] = []
    size: Optional[int] = None
    for e in events:
        more = len(json.dumps(e, ensure_ascii=False))
        if size is None or size + more > MOST_BYTES:
            out.append([])
            size = 0
        out[-1].append(e)
        size += more
    return out
