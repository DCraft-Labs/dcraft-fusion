"""Contracts with their versions, and what the writers get to know of them."""
from __future__ import annotations

import hashlib
from collections import defaultdict
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Iterable, List, Optional, Tuple
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.orm import Session, joinedload

from app.models.capture_choices import CaptureHold
from app.models.connection import Connection, Stream
from app.models.contracts import ContractReader, DataContract, DataContractCount, DataContractVersion
from app.models.platform import TableSchema
from app.models.source_destination import Destination
from app.services.platform import evidence
from app.services.platform.capture_holds import DECIDED
from app.services.platform.connect_tables import ref_of
from app.services.platform.contracts_body import Body, rules, schema_breaks
from app.services.platform.lineage_graph import newest_schemas

SILENT = timedelta(minutes=5)  # a writer reports every half minute


class Conflict(Exception):
    """Why a contract cannot be saved, for the person who did it."""


def save(db: Session, connection: Connection, stream: Stream, body: Body, *, by: UUID, enabled: bool = True, reason: str = "",
         expected: Optional[int] = None) -> DataContract:
    """The first contract of a table, or its next version. ``expected``: the version the person looked at. The caller commits."""
    row = db.query(DataContract).filter(DataContract.stream_id == stream.stream_id).with_for_update().first()
    if expected is not None and (row.number if row else 0) != expected:
        raise Conflict("Somebody changed this contract in the meantime. Open it again.")
    plain = body.model_dump()
    if row is None:
        ref = ref_of(stream, connection.destination)
        for other in db.query(Stream).join(DataContract, DataContract.stream_id == Stream.stream_id).filter(Stream.connection_id == connection.connection_id):
            if ref_of(other, connection.destination) == ref:
                raise Conflict(f"Another table of this connection fills {ref} too, and has a contract already.")
        row = DataContract(stream_id=stream.stream_id, connection_id=connection.connection_id, number=1, enabled=enabled, body=plain,
                           bank_id=connection.bank_id, sub_tenant_id=connection.sub_tenant_id, created_by=by)
        db.add(row)
    elif row.body == plain and row.enabled == enabled:
        return row
    else:
        row.number, row.enabled, row.body = row.number + 1, enabled, plain
    db.flush()
    db.add(DataContractVersion(contract_id=row.contract_id, number=row.number, enabled=enabled, body=plain, reason=reason, created_by=by))
    evidence.append(db, bank_id=connection.bank_id, actor=f"user:{by}", kind="data_contract", subject=ref_of(stream, connection.destination),
                    body={"contract_id": str(row.contract_id), "version": row.number, "enabled": enabled, "reason": reason,
                          "on_rows": body.on_rows, "on_schema": body.on_schema, "columns": len(body.columns)})
    db.flush()
    return row


def for_writer(db: Session, connection_id: UUID) -> Dict[str, Any]:
    """Every contract the writer of a connection has to check, by table at the destination."""
    tables: Dict[str, Any] = {}
    rows = _rows(db, DataContract.connection_id == connection_id, DataContract.enabled.is_(True))
    known: Dict[Tuple[str, str], List[TableSchema]] = defaultdict(list)
    if any(c.body["on_schema"] == "hold" for c, *_ in rows):
        for s in db.query(TableSchema).filter(TableSchema.connection_id == connection_id):
            known[s.source_schema, s.source_table].append(s)
    for contract, stream, conn, dest in rows:
        entry: Dict[str, Any] = {"contract_id": str(contract.contract_id), "number": contract.number, "rules": rules(contract.body)}
        if contract.body["on_schema"] == "hold":
            # The writer asks again when it meets a list of columns that is not named here. Columns from before
            # the newest good ones are history: rows that still wait with them do not hold the table.
            mine = known[stream.source_schema_name or "", stream.source_table_name]
            good = {s.schema_id: not schema_breaks(contract.body, s.columns or [], s.primary_keys or []) for s in mine}
            newest = max((i for i, ok in good.items() if ok), default=0)
            # A person who said "Continue" on the page of the connection has decided about that list already.
            decided = {f for (f,) in db.query(CaptureHold.fingerprint).filter(CaptureHold.stream_id == stream.stream_id, CaptureHold.status.in_(DECIDED))}
            entry["schemas"] = {str(s.schema_id): good[s.schema_id] or s.schema_id < newest or s.fingerprint in decided for s in mine}
        tables[ref_of(stream, dest)] = entry
    return {"digest": digest(tables), "tables": tables}


def digest(tables: Dict[str, Any]) -> str:
    """Of the contracts alone: a new list of columns does not make the writer look out of date."""
    return hashlib.sha256(evidence.canonical({ref: [t["contract_id"], t["number"]] for ref, t in tables.items()}).encode()).hexdigest()


def _rows(db: Session, *where: Any) -> List[Tuple[DataContract, Stream, Connection, Destination]]:
    return (db.query(DataContract, Stream, Connection, Destination).join(Stream, Stream.stream_id == DataContract.stream_id)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .options(joinedload(Destination.connector_definition)).filter(Connection.is_deleted.is_(False), *where).all())


def all_enabled(db: Session) -> List[Tuple[DataContract, Stream, Connection, Destination]]:
    return _rows(db, DataContract.enabled.is_(True))


def of_bank(db: Session, bank_id: Optional[UUID]) -> List[Tuple[DataContract, Stream, Connection, Destination]]:
    return _rows(db, Connection.bank_id.is_(None) if bank_id is None else Connection.bank_id == bank_id)


def counts(db: Session, contracts: Iterable[DataContract], days: int = 30) -> Dict[UUID, Dict[str, Any]]:
    """Of the present version: rows checked, and rows that broke each rule."""
    numbers = {c.contract_id: c.number for c in contracts}
    out: Dict[UUID, Dict[str, Any]] = {i: {"checked": 0, "broken": {}} for i in numbers}
    if not numbers:
        return out
    since = datetime.now(timezone.utc).date() - timedelta(days=days)
    query = (db.query(DataContractCount.contract_id, DataContractCount.number, DataContractCount.rule_id, func.sum(DataContractCount.rows),
                      func.max(DataContractCount.last_at))
             .filter(DataContractCount.contract_id.in_(numbers), DataContractCount.day > since)
             .group_by(DataContractCount.contract_id, DataContractCount.number, DataContractCount.rule_id))
    for contract_id, number, rule_id, rows, last_at in query:
        if number != numbers[contract_id]:
            continue
        if rule_id:
            out[contract_id]["broken"][rule_id] = {"rows": int(rows), "last_at": last_at}
        else:
            out[contract_id]["checked"] = int(rows)
    return out


def writer_state(db: Session, connection_ids: Iterable[UUID]) -> Dict[UUID, Dict[str, Any]]:
    """Whether the writer of each connection has the present contracts, and what it waits for."""
    ids = set(connection_ids)
    readers = {r.connection_id: r for r in db.query(ContractReader).filter(ContractReader.connection_id.in_(ids))}
    now, out = datetime.now(timezone.utc), {}
    for i in ids:
        r = readers.get(i)
        state = ("not_yet" if r is None else "silent" if now - r.seen_at > SILENT else
                 "current" if r.digest == for_writer(db, i)["digest"] else "older")
        out[i] = {"state": state, "seen_at": r.seen_at if r else None, "waiting": r.waiting if r else []}
    return out


def broken_now(db: Session, rows: List[Tuple[DataContract, Stream, Connection, Destination]]) -> Dict[UUID, List[str]]:
    """How the newest columns of each table differ from its contract."""
    newest = newest_schemas(db, {c.connection_id for c, *_ in rows})
    out = {}
    for contract, stream, conn, _dest in rows:
        s = newest.get((conn.connection_id, stream.source_schema_name or "", stream.source_table_name))
        out[contract.contract_id] = schema_breaks(contract.body, s.columns or [], s.primary_keys or []) if s else []
    return out


def removed(db: Session, contract: DataContract, connection: Connection, table_ref: str, by: UUID) -> None:
    """The evidence keeps that there was one. The caller commits."""
    evidence.append(db, bank_id=connection.bank_id, actor=f"user:{by}", kind="data_contract", subject=table_ref,
                    body={"contract_id": str(contract.contract_id), "version": contract.number, "removed": True})
    db.delete(contract)
