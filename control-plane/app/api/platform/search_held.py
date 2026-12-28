"""AI search: documents that wait for a person, because their text may give orders to a language model."""
from __future__ import annotations

from typing import Any, List
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Path, Response, status
from pydantic import BaseModel
from redis.exceptions import RedisError
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, scoped_part
from app.api.platform.search import can_write, destinations
from app.auth.dependencies import CurrentUser
from app.database import get_db
from app.models.connection import Connection
from app.services.audit_log import record_audit
from app.services.platform import connect_settings, search_held, search_model

router = APIRouter()
LETTER = Path(pattern=r"^\d{1,20}-\d{1,20}$")


class HeldOut(BaseModel):
    connection_id: UUID
    connection_name: str
    destination_id: UUID
    destination_name: str
    letter: str
    table_ref: str
    at: str
    why: str
    let_through: bool  # a person did, and it is stored in a few minutes


class HeldList(BaseModel):
    checked: List[str]  # names of the stores with the check switched on
    unchecked: List[str]
    documents: List[HeldOut]


class PassageOut(BaseModel):
    text: str
    rules: List[str]
    held: bool


class LookOut(BaseModel):
    document: str
    passages: List[PassageOut]


def _no_redis() -> HTTPException:
    return HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="Redis does not answer. Try again.")


@router.get("", response_model=HeldList)
def list_held(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    out = HeldList(checked=[], unchecked=[], documents=[])
    for d in destinations(db, user):
        (out.checked if search_held.on(d) else out.unchecked).append(d.destination_name)
        for c in scoped_part(db.query(Connection), Connection, user).filter(Connection.destination_id == d.destination_id, Connection.is_deleted.is_(False)):
            try:
                found = search_held.of_connection(c.connection_id)
            except RedisError as exc:
                raise _no_redis() from exc
            left = search_held.pending(db, [c.connection_id]) if found else set()
            out.documents += [HeldOut(connection_id=c.connection_id, connection_name=c.connection_name, destination_id=d.destination_id,
                                      destination_name=d.destination_name, letter=h.letter, table_ref=h.table_ref, at=h.at, why=h.why,
                                      let_through=(str(c.connection_id), h.letter) in left) for h in found]
    return out


def _one(db: Session, connection_id: UUID, letter: str, user: CurrentUser) -> Any:
    gone = HTTPException(status.HTTP_404_NOT_FOUND, detail="This document no longer waits")
    connection = scoped_part(db.query(Connection), Connection, user).filter(Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).first()
    destination = connection and next((d for d in destinations(db, user) if d.destination_id == connection.destination_id), None)
    if destination is None:
        raise gone
    try:
        held = search_held.find(connection_id, letter)
    except RedisError as exc:
        raise _no_redis() from exc
    if held is None:
        raise gone
    return destination, connection, held


@router.get("/{connection_id}/{letter}", response_model=LookOut, summary="The passages of the document that look like orders")
def look(connection_id: UUID, response: Response, letter: str = LETTER, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    destination, connection, held = _one(db, connection_id, letter, user)
    # The person may not see this document at its source, so it leaves a trace before anything is shown.
    record_audit(db, "search.held.look", user=user, resource_type="connection", resource_id=str(connection_id), details={"letter": letter, "table": held.table_ref})
    response.headers["Cache-Control"] = "no-store"
    try:
        return search_held.look(db, destination, connection, held)
    except search_held.NotShown as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc)) from exc
    except connect_settings.Invalid as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This document is too large to be shown again") from exc
    except connect_settings.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc)) from exc
    except RedisError as exc:
        raise _no_redis() from exc


@router.post("/{connection_id}/{letter}/release", status_code=status.HTTP_202_ACCEPTED, summary="Store exactly this text")
def release(connection_id: UUID, letter: str = LETTER, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    destination, connection, held = _one(db, connection_id, letter, user)
    try:
        search_held.release(db, destination, connection, held, actor(user))
    except search_model.Refused as exc:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc)) from exc
    db.commit()
    return {"minutes": round(search_model.SETTLES.total_seconds() / 60)}


@router.post("/{connection_id}/{letter}/keep-out", status_code=status.HTTP_204_NO_CONTENT, summary="Never store this version")
def keep_out(connection_id: UUID, letter: str = LETTER, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    destination, connection, held = _one(db, connection_id, letter, user)
    try:
        search_held.keep_out(db, destination, connection, held, actor(user))
    except RedisError as exc:
        raise _no_redis() from exc
    return Response(status_code=status.HTTP_204_NO_CONTENT)
