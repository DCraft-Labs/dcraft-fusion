"""Data residency (#9): assessments of transfers. Routes: contract/api.md."""
from __future__ import annotations

from datetime import date
from typing import Any, Callable, Dict, List
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from pydantic import Field, field_validator
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.schemas.platform import Strict
from app.services.platform import evidence, policyd, residency_assessments as assessments, residency_document, residency_map

enabled = module_enabled("residency")
router = APIRouter(dependencies=[Depends(enabled)])
can_write = require_permission("platform:write")
KEYS = {k for k, _, _ in assessments.QUESTIONS}


class DraftIn(Strict):
    connection_id: UUID
    place: str = Field(min_length=3, max_length=300)
    answers: Dict[str, str]
    review_on: date

    @field_validator("answers")
    @classmethod
    def _known(cls, value: Dict[str, str]) -> Dict[str, str]:
        if set(value) - KEYS or any(len(v) > 10_000 for v in value.values()):
            raise ValueError("an answer belongs to no question, or is longer than 10,000 characters")
        return value


class DecisionIn(Strict):
    approve: bool
    remark: str = Field("", max_length=2000)


class NeededIn(Strict):
    needed: bool


def _do(work: Callable[[], Any]) -> Any:
    try:
        return work()
    except assessments.Refused as exc:
        raise HTTPException(exc.code, detail=str(exc))
    except policyd.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))


@router.get("/assessments")
def list_assessments(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """Transfers of personal data that leave a country, and those that may."""
    row = residency_map.setting(db, user.bank_id)
    rows: List[Dict[str, Any]] = _do(lambda: assessments.listed(db, user.bank_id))
    return {"alert_when_missing": bool(row and (row.options or {}).get("assessments_needed")), "transfers": rows}


@router.put("/assessments/needed", status_code=status.HTTP_204_NO_CONTENT)
def set_needed(body: NeededIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    """Whether a missing assessment raises an alert. It never stops a connection."""
    row = residency_map.setting(db, user.bank_id, lock=True)
    if row is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The residency module is switched off")
    row.options = {**(row.options or {}), "assessments_needed": body.needed}
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="residency_assessments", subject="residency", body={"needed": body.needed})
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.get("/assessments/form")
def get_form(connection_id: UUID, place: str = Query(max_length=300), db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    return _do(lambda: assessments.one(db, user.bank_id, connection_id, place, user.user_id))


@router.put("/assessments")
def save_draft(body: DraftIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    a = _do(lambda: assessments.write(db, user.bank_id, body.connection_id, body.place, body.answers, body.review_on, user.user_id))
    out = {"transfer_assessment_id": a.transfer_assessment_id, "state": a.state}
    db.commit()
    return out


@router.post("/assessments/{ident}/ask")
def ask_for_approval(ident: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    a = _do(lambda: assessments.ask(db, user.bank_id, ident, user.user_id))
    db.commit()
    return {"transfer_assessment_id": ident, "state": a.state}


@router.post("/assessments/{ident}/decision")
def decide(ident: UUID, body: DecisionIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    a = _do(lambda: assessments.decide(db, user.bank_id, ident, body.approve, body.remark.strip(), user.user_id))
    db.commit()
    return {"transfer_assessment_id": ident, "state": a.state}


@router.get("/assessments/{ident}/export")
def export(ident: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    return Response(_do(lambda: residency_document.export(db, user.bank_id, ident)), media_type="text/html; charset=utf-8", headers={
        "Content-Disposition": 'attachment; filename="transfer-assessment.html"', "Cache-Control": "no-store",
        "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'"})
