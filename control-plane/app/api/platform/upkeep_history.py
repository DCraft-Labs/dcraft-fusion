"""Keeping every version of a table's rows, and changing several tables in one step (included by ``upkeep``)."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel
from sqlalchemy.orm import Session

from app.api.platform import upkeep_places as places
from app.api.platform.deps import actor, scoped_part
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.connection import Connection
from app.schemas.platform import Strict
from app.services.platform import evidence, upkeep_catalogs as catalogs, upkeep_history as history
from app.services.platform import upkeep_destinations as destinations, upkeep_scheduler as scheduler
from app.services.platform.upkeep_copies import HISTORY
from app.services.platform.upkeep_models import LakeWriterOptions

router = APIRouter()
can_write = require_permission("platform:write")
Mode = Literal["off", "beside", "instead"]


class LastRun(BaseModel):
    status: str
    finished_at: Optional[datetime]
    result: Dict[str, Any]
    error: Optional[str]


class HistoryOut(BaseModel):
    mode: Mode
    history_table: str
    refused: Dict[str, str]  # modes that are not possible for this table, and why
    since: Optional[datetime] = None
    taken: bool = True  # the lake writer works with the present choice
    begins: bool = False  # the history does not hold every present row yet
    reload_due: bool = False  # the table is loaded again as soon as that is possible
    last_run: Optional[LastRun] = None


class HistoryIn(Strict):
    mode: Mode
    confirm: bool = False


def _connection(db: Session, user: CurrentUser, connection_id: Optional[UUID]) -> Optional[Connection]:
    if connection_id is None:
        return None
    return scoped_part(db.query(Connection), Connection, user).filter(
        Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).first()


def _refused(db: Session, user: CurrentUser, conn: Optional[Connection], ref: str, place: Dict[str, Any]) -> Dict[str, str]:
    if conn is None:
        reason = "No connection copies this table"
        return {history.BESIDE: reason, history.INSTEAD: reason}
    try:
        catalog = places.lake(db, user, place)["catalog"]
    except HTTPException as exc:
        return {history.BESIDE: str(exc.detail), history.INSTEAD: str(exc.detail)}
    found = {mode: history.refusal(db, conn, ref, catalog, mode) for mode in (history.BESIDE, history.INSTEAD)}
    return {mode: reason for mode, reason in found.items() if reason}


def _describe(db: Session, user: CurrentUser, ref: str, place: Dict[str, Any]) -> Dict[str, Any]:
    conn = _connection(db, user, place["connection_id"])
    row = history.of_table(db, conn.connection_id, ref) if conn else None
    out: Dict[str, Any] = {"mode": row.mode if row else history.OFF, "history_table": ref + HISTORY, "refused": _refused(db, user, conn, ref, place)}
    if row is None:
        return out
    last = history.last_job(db, row)
    return {**out, "since": row.since, "taken": row.taken_run == row.run, "reload_due": row.reload_due,
            "begins": row.mode != history.OFF and row.settled_at is None and not (
                last and last.status == "succeeded" and last.created_at > row.since and not (last.result or {}).get("more")),
            "last_run": None if last is None else LastRun(status=last.status, finished_at=last.finished_at, result=last.result or {},
                                                          error=last.error)}


@router.get("/tables/{table_ref}/history", response_model=HistoryOut)
def get_history(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    ref, place = places.find(db, user, table_ref)
    return _describe(db, user, ref, place)


@router.put("/tables/{table_ref}/history", response_model=HistoryOut)
def set_history(table_ref: str, body: HistoryIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    ref, place = places.find(db, user, table_ref)
    conn = _connection(db, user, place["connection_id"])
    row = history.of_table(db, conn.connection_id, ref) if conn else None
    before = row.mode if row else history.OFF
    if body.mode == before:
        return _describe(db, user, ref, place)
    reason = _refused(db, user, conn, ref, place).get(body.mode)
    if body.mode == history.INSTEAD and not reason:  # so that there is a way back
        back = history.reload_refusal(db, conn)
        reason = back and f"The table could not be brought up to date again later: {back}"
    if reason:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=reason)
    if history.INSTEAD in (before, body.mode) and not body.confirm:
        text = (f"{ref} itself then stands still: only {ref}{HISTORY} shows new rows" if body.mode == history.INSTEAD
                else f"{ref} stood still meanwhile, so the whole table is loaded again from the source")
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"{text}. Send confirm: true to go on")
    history.choose(db, conn, ref, body.mode, user.user_id)
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="history_change", subject=ref, body={"from": before, "to": body.mode})
    db.commit()
    return _describe(db, user, ref, place)


class OneStepOut(BaseModel):
    connection_id: UUID
    connection_name: str
    catalog: Optional[str]
    on: bool
    possible: Literal["yes", "server", "no"]
    note: Optional[str]


class OneStepIn(Strict):
    on: bool


_NOTE = {"no": "The {} catalog has no commit for several tables",
         "server": "Not every REST catalog has a commit for several tables. The lake writer asks the server. If it has none, the tables are "
                   "written one after another and an alert says so"}
_MONGO = "MongoDB does not tell the end of every transaction in the same way, so here the tables only agree roughly"


def _one_step(db: Session, conn: Connection) -> OneStepOut:
    out = {"connection_id": conn.connection_id, "connection_name": conn.connection_name, "catalog": None, "possible": "no"}
    row = db.query(LakeWriterOptions).filter(LakeWriterOptions.connection_id == conn.connection_id).first()
    out["on"] = bool(row and row.one_step)
    try:
        kind = catalogs.CATALOGS[scheduler.lake_of(conn.destination, conn.bank_id)["catalog"]]
    except destinations.Unsupported as exc:
        return OneStepOut(**out, note=str(exc))
    out.update(catalog=kind.label, possible=kind.one_step)
    notes = [_NOTE[kind.one_step].format(kind.label)] if kind.one_step in _NOTE else []
    if kind.one_step != "no" and (conn.source.connector_definition.connector_type or "").lower() in ("mongodb", "mongo"):
        notes.append(_MONGO)
    return OneStepOut(**out, note=". ".join(notes) or None)


@router.get("/one-step", response_model=List[OneStepOut])
def list_one_step(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    rows = scoped_part(db.query(Connection), Connection, user).filter(Connection.is_deleted.is_(False)).order_by(Connection.connection_name)
    return [_one_step(db, c) for c in rows if c.destination and destinations.is_lake(c.destination)]


@router.put("/one-step/{connection_id}", response_model=OneStepOut)
def set_one_step(connection_id: UUID, body: OneStepIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    conn = _connection(db, user, connection_id)
    if conn is None or not conn.destination or not destinations.is_lake(conn.destination):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    now = _one_step(db, conn)
    if body.on and now.possible == "no":
        raise HTTPException(status.HTTP_409_CONFLICT, detail=now.note)
    if body.on != now.on:
        row = db.query(LakeWriterOptions).filter(LakeWriterOptions.connection_id == connection_id).first()
        if row is None:
            row = LakeWriterOptions(connection_id=connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id, created_by=user.user_id)
            db.add(row)
        row.one_step = body.on
        evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="one_step_change", subject=str(connection_id), body={"on": body.on})
        db.commit()
    return _one_step(db, conn)
