"""AI access (#5): what tools say about themselves, and who approved it."""
from __future__ import annotations

from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import Field
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, worker_token
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.schemas.platform import Strict
from app.services.platform import access_tools

router = APIRouter(dependencies=[Depends(module_enabled("access"))])
internal = APIRouter(dependencies=[Depends(worker_token)])  # for policyd
can_write = require_permission("platform:write")
HASH = r"^[0-9a-f]{64}$"


class DefinitionIn(Strict):
    tool: str = Field(min_length=1, max_length=1000)
    hash: str = Field(pattern=HASH)
    text: str = Field(max_length=30_000)
    rules: List[str] = Field(default_factory=list, max_length=50)
    why: str = Field("", max_length=2000)
    passage: str = Field("", max_length=5000)
    suspicious: bool = False


class AnswersIn(Strict):
    tool: str = Field(min_length=1, max_length=1000)
    rules: List[str] = Field(default_factory=list, max_length=50)
    why: str = Field("", max_length=2000)
    count: int = Field(ge=1)
    blocked: bool


class SeenIn(Strict):
    bank_id: Optional[UUID] = None
    definitions: List[DefinitionIn] = Field(default_factory=list, max_length=1000)
    answers: List[AnswersIn] = Field(default_factory=list, max_length=1000)


class DecisionIn(Strict):
    decision: Literal["approve", "refuse"]
    seen_hash: str = Field(pattern=HASH)  # the text the person looked at


@internal.post("/tools")
def add_seen(body: SeenIn, db: Session = Depends(get_db)) -> Dict[str, int]:
    return {"waiting": access_tools.store(db, body.bank_id, [d.model_dump() for d in body.definitions], [a.model_dump() for a in body.answers])}


@router.get("/tools")
def list_tools(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> List[Dict[str, Any]]:
    """The tools, prompts and greetings that agents were shown. What waits for a person comes first."""
    return access_tools.listed(db, user.bank_id)


def _pin(db: Session, user: CurrentUser, pin_id: UUID, lock: bool = False):
    row = access_tools.get(db, user.bank_id, pin_id, lock)
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


@router.get("/tools/{pin_id}")
def read_tool(pin_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """The approved text and the one that was seen last."""
    return access_tools.shown(_pin(db, user, pin_id))


@router.post("/tools/{pin_id}/decision")
def decide(pin_id: UUID, body: DecisionIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """Approve or refuse the text that was seen last."""
    row = _pin(db, user, pin_id, lock=True)
    try:
        access_tools.decide(db, row, body.seen_hash, body.decision == "approve", actor(user))
    except access_tools.Moved:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The tool changed again, or somebody else decided. Look at it once more")
    db.commit()
    return access_tools.shown(row)


@router.delete("/tools/{pin_id}", status_code=status.HTTP_204_NO_CONTENT)
def forget_tool(pin_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    """Take it off the list, for a tool that is gone. When it is seen again, it counts as new."""
    access_tools.forget(db, _pin(db, user, pin_id, lock=True), actor(user))
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
