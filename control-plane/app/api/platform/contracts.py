"""Data contracts: for people, and for the writers that check them."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Literal, Optional, Tuple
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform.deps import worker_token
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.connection import Connection, Stream
from app.models.contracts import DataContract, DataContractVersion
from app.services.platform import contracts_body, contracts_export, contracts_store, contracts_watch, lineage_places, lineage_search, table_owners
from app.services.platform.connect_tables import ref_of, schema_of
from app.services.platform.contracts_body import SCHEMA, Body
from app.services.platform.lineage_graph import newest_schemas

router = APIRouter()
internal = APIRouter(dependencies=[Depends(worker_token)])
can_write = require_permission("platform:write")


class Broken(BaseModel):
    rule_id: str
    text: str
    rows: int
    last_at: datetime


class Waiting(BaseModel):
    rule_id: str
    text: str
    rows: int
    since: datetime


class ContractOut(BaseModel):
    contract_id: UUID
    stream_id: UUID
    connection_id: UUID
    connection_name: str
    table_ref: str
    number: int
    enabled: bool
    body: Body
    updated_at: datetime
    owner: Optional[Dict[str, Any]]
    checked_rows: int = Field(description="In the last 30 days, with the present version")
    broken_rows: List[Broken]
    columns_differ: List[str]
    behind_minutes: Optional[float] = Field(None, description="Only for one contract with a limit; empty: not measured")
    writer: Literal["not_yet", "silent", "current", "older"] = Field(description="Whether the writer checks the present version")
    writer_seen_at: Optional[datetime]
    waiting: List[Waiting]


class ContractIn(BaseModel):
    body: Body
    enabled: bool = True
    reason: str = Field("", max_length=1000)
    expected_number: int = Field(ge=0, description="The version the change is based on; 0 for a new contract")


class Decision(BaseModel):
    rule_id: str = Field(max_length=300)
    action: Literal["warn", "aside", "accept"] = Field(description="warn: write the rows and tell; aside: set them aside; accept: agree to the present columns")
    expected_number: int


class DraftOut(BaseModel):
    stream_id: UUID
    connection_id: UUID
    connection_name: str
    table_ref: str
    number: int
    enabled: bool
    body: Optional[Body] = Field(description="Empty while the source has not sent the columns yet")


def _stream(db: Session, user: CurrentUser, stream_id: UUID) -> Tuple[Stream, Connection]:
    query = (db.query(Stream, Connection).join(Connection, Connection.connection_id == Stream.connection_id)
             .filter(Stream.stream_id == stream_id, Connection.is_deleted.is_(False)))
    found = query.filter(Connection.bank_id.is_(None) if user.bank_id is None else Connection.bank_id == user.bank_id).first()
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This table is not copied")
    return found


def _contract(db: Session, user: CurrentUser, contract_id: UUID):
    found = next((r for r in contracts_store.of_bank(db, user.bank_id) if r[0].contract_id == contract_id), None)
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Contract not found")
    return found


def _shown(db: Session, user: CurrentUser, rows: list) -> List[ContractOut]:
    counts = contracts_store.counts(db, [c for c, *_ in rows])
    differ, writers = contracts_store.broken_now(db, rows), contracts_store.writer_state(db, {c.connection_id for _, _, c, _ in rows})
    owners = table_owners.of_many(db, user.bank_id, [ref_of(s, d) for _, s, _, d in rows])
    out = []
    for contract, stream, conn, dest in rows:
        ref, writer, count = ref_of(stream, dest), writers[conn.connection_id], counts[contract.contract_id]
        out.append(ContractOut(
            contract_id=contract.contract_id, stream_id=stream.stream_id, connection_id=conn.connection_id, connection_name=conn.connection_name,
            table_ref=ref, number=contract.number, enabled=contract.enabled, body=contract.body, updated_at=contract.updated_at, owner=owners.get(ref),
            checked_rows=count["checked"], columns_differ=differ[contract.contract_id], writer=writer["state"], writer_seen_at=writer["seen_at"],
            broken_rows=[Broken(rule_id=r, text=contracts_body.words(r), **c) for r, c in sorted(count["broken"].items())],
            waiting=[Waiting(rule_id=w["rule_id"], text=contracts_body.words(w["rule_id"]), rows=w["rows"], since=w["since"])
                     for w in writer["waiting"] if w["contract_id"] == str(contract.contract_id)]))
    return sorted(out, key=lambda c: (not c.waiting, not (c.columns_differ or c.broken_rows), c.table_ref))


@router.get("", response_model=List[ContractOut], summary="Every contract; those that need somebody first")
def list_contracts(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[ContractOut]:
    return _shown(db, user, contracts_store.of_bank(db, user.bank_id))


@router.get("/for-table/{stream_id}", response_model=DraftOut, summary="The contract of a table, or a first proposal from its present columns")
def for_table(stream_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> DraftOut:
    stream, conn = _stream(db, user, stream_id)
    found = db.query(DataContract).filter(DataContract.stream_id == stream_id).first()
    body = found.body if found else None
    if found is None:
        s = newest_schemas(db, [conn.connection_id]).get((conn.connection_id, stream.source_schema_name or "", stream.source_table_name))
        body = contracts_body.draft(s.columns, stream.primary_keys or s.primary_keys or []) if s and s.columns else None
    return DraftOut(stream_id=stream_id, connection_id=conn.connection_id, connection_name=conn.connection_name, table_ref=ref_of(stream, conn.destination),
                    number=found.number if found else 0, enabled=found.enabled if found else True, body=body)


@router.put("/for-table/{stream_id}", response_model=ContractOut, summary="Save the first contract of a table, or its next version")
def save(stream_id: UUID, payload: ContractIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> ContractOut:
    stream, conn = _stream(db, user, stream_id)
    row = _save(db, conn, stream, payload.body, user, payload.enabled, payload.reason, payload.expected_number)
    return _shown(db, user, [_contract(db, user, row.contract_id)])[0]


def _save(db: Session, conn: Connection, stream: Stream, body: Body, user: CurrentUser, enabled: bool, reason: str, expected: int) -> DataContract:
    try:
        row = contracts_store.save(db, conn, stream, body, by=user.user_id, enabled=enabled, reason=reason, expected=expected)
    except contracts_store.Conflict as exc:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc)) from exc
    db.commit()
    return row


@router.get("/{contract_id}", response_model=ContractOut)
def one(contract_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> ContractOut:
    row = _contract(db, user, contract_id)
    out = _shown(db, user, [row])[0]
    if row[0].body.get("fresh_minutes"):
        out.behind_minutes = contracts_watch.behind_minutes(db, row[2])
    return out


@router.get("/{contract_id}/versions", summary="Every version, newest first")
def versions(contract_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    _contract(db, user, contract_id)
    rows = db.query(DataContractVersion).filter(DataContractVersion.contract_id == contract_id).order_by(DataContractVersion.number.desc()).limit(200)
    return [{"number": v.number, "enabled": v.enabled, "body": v.body, "reason": v.reason, "created_by": v.created_by, "created_at": v.created_at} for v in rows]


@router.post("/{contract_id}/decide", response_model=ContractOut, summary="Let a table that waits go on. This makes a new version of the contract")
def decide(contract_id: UUID, payload: Decision, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> ContractOut:
    contract, stream, conn, _dest = _contract(db, user, contract_id)
    body = Body.model_validate(contract.body)
    if payload.rule_id == SCHEMA:
        if payload.action == "aside":
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Changed columns concern every row. Accept them, or only warn.")
        if payload.action == "warn":
            body.on_schema = "warn"
        else:
            body = _as_it_is(db, conn, stream, body)
        reason = "Changed columns accepted" if payload.action == "accept" else "Changed columns only warn from now on"
    else:
        name = payload.rule_id.partition(":")[2]
        column = next((c for c in body.columns if c.name == name), None)
        if column is None or payload.action == "accept":
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Choose to write the rows and warn, or to set them aside")
        column.action = payload.action
        reason = f"{contracts_body.words(payload.rule_id)}: {'rows are written, with a warning' if payload.action == 'warn' else 'rows are set aside'}"
    _save(db, conn, stream, body, user, contract.enabled, reason, payload.expected_number)
    return _shown(db, user, [_contract(db, user, contract_id)])[0]


def _as_it_is(db: Session, conn: Connection, stream: Stream, body: Body) -> Body:
    """The contract with the present columns; what was said about a column that is still there stays."""
    s = newest_schemas(db, [conn.connection_id]).get((conn.connection_id, stream.source_schema_name or "", stream.source_table_name))
    if s is None or not s.columns:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The present columns are not known")
    now = {c["name"].lower(): c for c in s.columns}
    plain = body.model_dump()
    plain["columns"] = [{**c, "type": now[c["name"].lower()].get("type") if c["type"] else None} for c in plain["columns"] if c["name"].lower() in now]
    plain["keys"] = s.primary_keys or [] if plain["keys"] else []
    have = {c["name"].lower() for c in plain["columns"]}
    plain["columns"] += [{"name": now[k.lower()]["name"], "type": now[k.lower()].get("type"), "required": True} for k in plain["keys"]
                         if k.lower() not in have and k.lower() in now]
    try:
        return Body.model_validate(plain)
    except ValueError as exc:  # for example, the allowed values are not numbers any more
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The present columns do not fit the rest of the contract. Change it on its page.") from exc


@router.delete("/{contract_id}", status_code=status.HTTP_204_NO_CONTENT, response_model=None)
def remove(contract_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> None:
    contract, stream, conn, dest = _contract(db, user, contract_id)
    contracts_store.removed(db, contract, conn, ref_of(stream, dest), user.user_id)
    db.commit()


@router.get("/{contract_id}/export", summary="As a document of the Open Data Contract Standard")
def export(contract_id: UUID, number: Optional[int] = Query(None, ge=1), db: Session = Depends(get_db),
           user: CurrentUser = Depends(get_current_user)) -> Response:
    contract, stream, _conn, dest = _contract(db, user, contract_id)
    version = db.get(DataContractVersion, (contract_id, number or contract.number))
    if version is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="There is no such version")
    ref = ref_of(stream, dest)
    tags = {column: found for (table, column), found in lineage_search.tags(db, user.bank_id).items() if table == ref}
    at = lineage_places.of_destination(dest, schema_of(stream, dest), stream.destination_table_name or stream.source_table_name)
    text = contracts_export.as_odcs(contract_id, version.number, version.enabled, version.body, ref, at, table_owners.of(db, user.bank_id, ref), tags)
    return Response(text, media_type="application/yaml", headers={"Content-Disposition": f'attachment; filename="contract-v{version.number}.odcs.yaml"'})


# ── For the writers ─────────────────────────────────────────────────────────
class CheckedIn(BaseModel):
    contract_id: UUID
    number: int = Field(ge=1)
    rows: int = Field(ge=0)
    broken: Dict[str, int] = Field({}, max_length=4000)


class WaitingIn(BaseModel):
    contract_id: UUID
    rule_id: str = Field(max_length=300)
    rows: int = Field(ge=0)


class ReportIn(BaseModel):
    """Names of rules and numbers of rows. Never a value."""
    digest: str = Field(max_length=64)
    checked: List[CheckedIn] = Field([], max_length=5000)
    waiting: List[WaitingIn] = Field([], max_length=5000)


def _connection(db: Session, connection_id: UUID) -> Connection:
    found = db.query(Connection).filter(Connection.connection_id == connection_id).first()
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    return found


@internal.get("/{connection_id}", summary="The contracts that the writer of a connection checks")
def for_writer(connection_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    _connection(db, connection_id)
    return contracts_store.for_writer(db, connection_id)


@internal.post("/{connection_id}/report", status_code=status.HTTP_204_NO_CONTENT, response_model=None, summary="What a writer found, and what it waits for")
def report(connection_id: UUID, payload: ReportIn, db: Session = Depends(get_db)) -> None:
    contracts_watch.report(db, _connection(db, connection_id), payload.digest, [c.model_dump() for c in payload.checked], [w.model_dump() for w in payload.waiting])
    db.commit()
