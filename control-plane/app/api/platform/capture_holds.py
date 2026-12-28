"""Capture, for people: changes of a table for which a connection waits, and the decision about them."""
from __future__ import annotations

from datetime import datetime
from typing import List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel
from sqlalchemy.orm import Session

from app.api.platform.capture_tables import connection_of, may_reload
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.connection import Stream
from app.services.audit_log import record_audit
from app.services.platform import capture_holds as holds, capture_logs, capture_tables

router = APIRouter()


class Change(BaseModel):
    kind: str  # removed, renamed, type, key, contract
    text: str


class HoldOut(BaseModel):
    hold_id: UUID
    stream_id: UUID
    table: str
    changes: List[Change]
    opened_at: datetime
    time_left: str  # how long the source keeps its log while this waits


class DecisionIn(BaseModel):
    decision: Literal["continue", "reload"]


class DecisionOut(BaseModel):
    message: str


@router.get("/connections/{connection_id}/holds", response_model=List[HoldOut], summary="Changes that wait for a decision")
def list_holds(connection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(require_permission("connections:read"))) -> List[HoldOut]:
    connection = connection_of(db, connection_id, user)
    found = holds.waiting(db, connection_id)
    left = capture_logs.describe(db, connection.source) if found else ""
    return [HoldOut(time_left=left, hold_id=h.hold_id, stream_id=h.stream_id, table=".".join(p for p in (s.source_schema_name, s.source_table_name) if p),
                    changes=h.changes, opened_at=h.opened_at) for h, s in found]


@router.post("/connections/{connection_id}/holds/{hold_id}", response_model=DecisionOut, summary="Go on after a change, or load the table again")
def decide(connection_id: UUID, hold_id: UUID, body: DecisionIn, db: Session = Depends(get_db),
           user: CurrentUser = Depends(require_permission("connections:update"))) -> DecisionOut:
    connection = connection_of(db, connection_id, user)
    hold: Optional[holds.CaptureHold] = next((h for h, _ in holds.waiting(db, connection_id) if h.hold_id == hold_id), None)
    if hold is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Nothing waits for this decision any more.")
    again = body.decision == "reload"
    if again:
        may_reload(db, connection)
        capture_tables.request(db, connection, [db.get(Stream, hold.stream_id)], user.user_id)
    holds.decide(hold, holds.RELOADED if again else holds.CONTINUED, user.user_id)
    holds.tell_decided(db, connection)
    record_audit(db, "connection.decide_change", user=user, resource_type="connection", resource_id=str(connection_id),
                 details={"decision": body.decision, "changes": [c["text"] for c in hold.changes]})
    db.commit()
    return DecisionOut(message="The capture worker goes on within a minute" + (" and loads the table again." if again else ", from the place where it stopped."))
