"""Capture, for people: how a connection copies, and starting the next copy of one that copies once."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import AwareDatetime, BaseModel, Field, model_validator
from sqlalchemy.orm import Session

from app.api.platform.capture_tables import connection_of
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.connection import Connection
from app.services.audit_log import record_audit
from app.services.platform import capture_holds, capture_modes as modes, capture_table_checks

router = APIRouter()
A_YEAR = 366 * 24 * 60


class ModeOut(BaseModel):
    copy_mode: str
    repeat_minutes: Optional[int] = None
    next_copy_at: Optional[datetime] = None
    last_copy_at: Optional[datetime] = None
    on_breaking_change: str
    not_possible: dict = {}  # way of copying -> why this connection cannot do it
    warning: str = ""
    message: str = ""


class ModeIn(BaseModel):
    copy_mode: Literal["follow", "once", "changes"]
    repeat_minutes: Optional[int] = Field(None, ge=modes.SHORTEST_REPEAT, le=A_YEAR)
    next_copy_at: Optional[AwareDatetime] = None
    on_breaking_change: Literal["continue", "hold"] = "continue"

    @model_validator(mode="after")
    def fits(self) -> "ModeIn":
        if self.copy_mode != modes.ONCE and (self.repeat_minutes or self.next_copy_at):
            raise ValueError("Only a connection that copies once can repeat its copy.")
        if self.next_copy_at and not self.repeat_minutes:
            raise ValueError("Say how often the copy is repeated.")
        return self


def _shown(db: Session, connection: Connection, message: str = "") -> ModeOut:
    row, mode = modes.row_of(db, connection.connection_id), modes.mode_of(db, connection)
    reasons = {m: modes.why_not(connection, m) for m in (modes.FOLLOW, modes.ONCE, modes.CHANGES)}
    return ModeOut(
        copy_mode=mode, repeat_minutes=row.repeat_minutes if row else None, next_copy_at=row.next_copy_at if row else None,
        last_copy_at=row.last_copy_at if row else None, on_breaking_change=row.on_breaking_change if row else modes.CONTINUE,
        not_possible={m: why for m, why in reasons.items() if why}, warning=modes.ONLY_CHANGES if mode == modes.CHANGES else "", message=message)


@router.get("/connections/{connection_id}/mode", response_model=ModeOut)
def read_mode(connection_id: UUID, db: Session = Depends(get_db),
              user: CurrentUser = Depends(require_permission("connections:read"))) -> ModeOut:
    return _shown(db, connection_of(db, connection_id, user))


@router.put("/connections/{connection_id}/mode", response_model=ModeOut)
def change_mode(connection_id: UUID, body: ModeIn, db: Session = Depends(get_db),
                user: CurrentUser = Depends(require_permission("connections:update"))) -> ModeOut:
    connection = connection_of(db, connection_id, user)
    reason = modes.why_not(connection, body.copy_mode)
    if reason:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=reason)
    if body.next_copy_at and body.next_copy_at <= datetime.now(timezone.utc):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The next copy must begin in the future.")
    message = modes.change(db, connection, body.copy_mode, body.model_dump(exclude={"copy_mode"}), user.user_id)
    if body.on_breaking_change == modes.CONTINUE:
        capture_holds.stop_holding(db, connection, user.user_id)
    if connection.status == "active" and body.copy_mode != modes.ONCE:
        capture_table_checks.require(db, connection)
    record_audit(db, "connection.copy_mode", user=user, resource_type="connection", resource_id=str(connection_id),
                 details=body.model_dump(mode="json"))
    db.commit()
    return _shown(db, connection_of(db, connection_id, user), message)


@router.post("/connections/{connection_id}/copy-again", response_model=ModeOut, status_code=status.HTTP_202_ACCEPTED)
def copy_again(connection_id: UUID, db: Session = Depends(get_db),
               user: CurrentUser = Depends(require_permission("connections:update"))) -> ModeOut:
    """Starts the next full copy. Rows that are gone at the source leave the copy at its end."""
    connection = connection_of(db, connection_id, user)
    if modes.mode_of(db, connection) != modes.ONCE:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This connection follows changes. Use 'Load again' to copy its tables again.")
    if connection.status == "active":
        raise HTTPException(status.HTTP_409_CONFLICT, detail="A copy is running.")
    modes.start_again(db, connection, user.user_id)
    record_audit(db, "connection.copy_again", user=user, resource_type="connection", resource_id=str(connection_id), details={})
    db.commit()
    return _shown(db, connection_of(db, connection_id, user), "The capture worker starts within a minute.")
