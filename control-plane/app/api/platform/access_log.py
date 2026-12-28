"""The full access log of AI access control (#5)."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from fastapi.responses import StreamingResponse
from pydantic import Field
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, worker_token
from app.auth.dependencies import CurrentUser, require_permission
from app.database import SessionLocal, get_db
from app.schemas.platform import Strict
from app.services.platform import access_log, evidence

# It shows what every person and agent did, so reading it needs more than a look at the module.
router = APIRouter(dependencies=[Depends(module_enabled("access"))])
internal = APIRouter(dependencies=[Depends(worker_token)])  # for policyd and search
may_read = require_permission("platform:write")
Decision = Literal["allow", "mask", "filter", "deny", "lost"]


class CallIn(Strict):
    event_id: UUID
    at: datetime
    subject: str = Field(min_length=1, max_length=255)
    on_behalf_of: Optional[str] = Field(None, max_length=255)
    action: str = Field(min_length=1, max_length=20)
    engine: str = Field("", max_length=255)
    target: str = Field("", max_length=512)
    tables: List[str] = Field(default_factory=list, max_length=101)
    decision: Decision
    reason: Optional[str] = Field(None, max_length=1000)
    policy: Optional[str] = Field(None, max_length=80)
    hidden: int = Field(0, ge=0, le=2_000_000_000)


class CallsIn(Strict):
    bank_id: Optional[UUID] = None
    calls: List[CallIn] = Field(max_length=5000)


def wanted(since: Optional[datetime] = None, until: Optional[datetime] = None, subject: Optional[str] = Query(None, max_length=255),
           decision: Optional[Decision] = None, about: Optional[str] = Query(None, max_length=512)) -> Dict[str, Any]:
    if any(t is not None and t.tzinfo is None for t in (since, until)):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Write the time zone of since and until")
    return {"since": since, "until": until, "subject": subject, "decision": decision, "about": about}


@router.get("/log")
def list_log(filters: Dict[str, Any] = Depends(wanted), before_id: Optional[int] = None, limit: int = Query(100, ge=1, le=1000),
             db: Session = Depends(get_db), user: CurrentUser = Depends(may_read)) -> List[Dict[str, Any]]:
    """Newest first. ``about`` is part of a tool's name or a whole table."""
    names = access_log.Names(db, user.bank_id)
    return [names.shown(r) for r in access_log.search(db, user.bank_id, before_id=before_id, **filters).limit(limit)]


@router.get("/log/export")
def export_log(filters: Dict[str, Any] = Depends(wanted), db: Session = Depends(get_db), user: CurrentUser = Depends(may_read)) -> StreamingResponse:
    """All matching calls as CSV. That somebody took them is itself recorded."""
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="access_log_exported", subject="access_log",
                    body={k: v.isoformat() if isinstance(v, datetime) else v for k, v in filters.items() if v is not None})
    db.commit()

    def rows():
        with SessionLocal() as own:  # the request's session may be closed before the last row is out
            yield from access_log.as_csv(access_log.search(own, user.bank_id, **filters), access_log.Names(own, user.bank_id))

    return StreamingResponse(rows(), media_type="text/csv; charset=utf-8",
                             headers={"Content-Disposition": 'attachment; filename="access-log.csv"', "Cache-Control": "no-store"})


@internal.post("/log")
def add_log(body: CallsIn, db: Session = Depends(get_db)) -> Dict[str, int]:
    return {"stored": access_log.store(db, body.bank_id, [c.model_dump() for c in body.calls])}
