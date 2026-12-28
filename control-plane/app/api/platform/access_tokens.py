"""Tokens in the place of values: the key for the writers, and who may turn tokens back."""
from __future__ import annotations

import base64
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import Field
from sqlalchemy.orm import Session
from typing_extensions import Annotated

from app.api.platform.deps import module_enabled, worker_token
from app.api.platform.privacy import QuietRoute
from app.auth.dependencies import CurrentUser, has_permission, require_permission
from app.database import get_db
from app.models.connection import Connection
from app.schemas.platform import Strict
from app.services.platform import access_tokens as tokens

enabled = module_enabled("access")
router = APIRouter(dependencies=[Depends(enabled)], route_class=QuietRoute)
internal = APIRouter(dependencies=[Depends(worker_token)], route_class=QuietRoute)  # for the writers
can_write = require_permission("platform:write")
MOST = 1000


class KeyFor(Strict):
    connection_id: UUID


class ReaderIn(Strict):
    alone: bool = False


class OpenIn(Strict):
    values: List[Annotated[str, Field(pattern=r"^tk1\.[A-Za-z0-9_-]+$", max_length=1_000_000)]] = Field(min_length=1, max_length=MOST)
    reason: str = Field(min_length=5, max_length=1000)


class MakeIn(Strict):
    values: List[Annotated[str, Field(max_length=100_000)]] = Field(min_length=1, max_length=MOST)


class DecisionIn(Strict):
    approve: bool


def _http(exc: tokens.Refused) -> HTTPException:
    return HTTPException(exc.code, detail=str(exc))


@internal.post("/tokens/key")
def key_for_writer(body: KeyFor, response: Response, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Also while the access module is off: a column must not become readable because somebody switched a module off."""
    response.headers["Cache-Control"] = "no-store"
    conn = db.get(Connection, body.connection_id)
    if conn is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    try:
        key, seconds = tokens.key_for_writer(db, conn.bank_id)
    except tokens.Refused as exc:
        raise _http(exc)
    db.commit()
    return {"valid_for_seconds": seconds, "key": base64.b64encode(key).decode()}


@router.get("/tokens")
async def list_tokens(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """Tokenised columns, who may turn tokens back, and what was asked. Without values and without tokens."""
    return tokens.shown(db, user.bank_id, user.user_id, user.is_superuser or await has_permission(db, user.user_id, "platform:write"))


@router.put("/tokens/people/{user_id}", status_code=status.HTTP_204_NO_CONTENT)
def let_person(user_id: UUID, body: ReaderIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    try:
        tokens.let(db, user.bank_id, user_id, body.alone, user.user_id)
    except tokens.Refused as exc:
        raise _http(exc)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.delete("/tokens/people/{user_id}", status_code=status.HTTP_204_NO_CONTENT)
def end_person(user_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    try:
        tokens.end(db, user.bank_id, user_id, user.user_id)
    except tokens.Refused as exc:
        raise _http(exc)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


def _shown(ident: Any, state: str, values: Optional[List[Optional[str]]]) -> Dict[str, Any]:
    return {"token_opening_id": str(ident), "state": state, "values": values}


@router.post("/tokens/open")
def ask_to_open(body: OpenIn, response: Response, db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """``values`` is null while another person has to approve; null inside the list: not a token of this customer."""
    response.headers["Cache-Control"] = "no-store"
    try:
        row, values = tokens.ask(db, user.bank_id, user.user_id, body.values, body.reason)
    except tokens.Refused as exc:
        raise _http(exc)
    out = _shown(row.token_opening_id, row.state, values)
    db.commit()  # the entry in the ledger is there before the values leave
    return out


@router.post("/tokens/openings/{ident}/decision")
def decide(ident: UUID, body: DecisionIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    try:
        row = tokens.decide(db, user.bank_id, ident, body.approve, user.user_id)
    except tokens.Refused as exc:
        raise _http(exc)
    db.commit()
    return _shown(ident, row.state, None)


@router.post("/tokens/openings/{ident}/open")
def open_approved(ident: UUID, response: Response, db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """Shows the values once."""
    response.headers["Cache-Control"] = "no-store"
    try:
        values = tokens.open_(db, user.bank_id, user.user_id, ident)
    except tokens.Refused as exc:
        raise _http(exc)
    db.commit()
    return _shown(ident, "opened", values)


@router.post("/tokens/make")
def make_tokens(body: MakeIn, response: Response, db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """To look for a value in a tokenised column."""
    response.headers["Cache-Control"] = "no-store"
    try:
        out = tokens.make(db, user.bank_id, user.user_id, body.values)
    except tokens.Refused as exc:
        raise _http(exc)
    db.commit()
    return {"values": out}
