"""Deleting rows by age: choose days and column, look at the preview, switch on (#7, included by ``upkeep``)."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform import upkeep_places as places
from app.api.platform.deps import actor, scoped
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.platform import PlatformJob, TableRule
from app.schemas.platform import JobOut, Strict, UpkeepSettings
from app.services.platform import evidence, upkeep_facts as facts, upkeep_retention as retention
from app.services.platform import upkeep_scheduler as scheduler
from app.services.platform.upkeep_models import LakeRetention

router = APIRouter()
can_write = require_permission("platform:write")


class LastRun(BaseModel):
    status: str
    finished_at: Optional[datetime]
    result: Dict[str, Any]
    error: Optional[str]


class RetentionOut(BaseModel):
    days: Optional[int]
    time_column: Optional[str]
    columns: List[str]  # that hold a date or a time; empty until the table was measured
    state: Literal["off", "no_column", "needs_preview", "previewing", "ready", "on", "held"]
    holds: int
    preview: Optional[Dict[str, Any]]
    preview_at: Optional[datetime]
    preview_error: Optional[str]
    approved_at: Optional[datetime]
    last_run: Optional[LastRun]


class RetentionIn(Strict):
    days: Optional[int] = Field(None, ge=1, le=36500)
    time_column: Optional[str] = Field(None, min_length=1, max_length=255)


class ApproveIn(Strict):
    rows: int  # as the preview said: whoever approves has seen the number


def _rule(db: Session, user: CurrentUser, ref: str) -> Optional[TableRule]:
    return scoped(db.query(TableRule), TableRule, user).filter(TableRule.table_ref == ref).first()


def _last(db: Session, user: CurrentUser, ref: str, destination_id: Optional[UUID], kind: str) -> Optional[PlatformJob]:
    return (scoped(db.query(PlatformJob), PlatformJob, user)
            .filter(PlatformJob.module == "upkeep", PlatformJob.kind == kind, PlatformJob.table_ref == ref,
                    PlatformJob.destination_id == destination_id).order_by(PlatformJob.created_at.desc()).first())


def _describe(db: Session, user: CurrentUser, ref: str, place: Dict[str, Any]) -> Dict[str, Any]:
    rule, row, destination_id = _rule(db, user, ref), retention.find(db, user.bank_id, ref), place["destination_id"]
    days, known = rule.retention_days if rule else None, facts.find(db, user.bank_id, destination_id, ref)
    held = len(retention.holds(db, user.bank_id, ref))
    preview = _last(db, user, ref, destination_id, retention.PREVIEW)
    run = _last(db, user, ref, destination_id, retention.RUN)
    fits = retention.preview_fits(row, days, destination_id)
    failed = None
    if days is None:
        state = "off"
    elif row is None or not row.time_column:
        state = "no_column"
    elif retention.approved(row, days, destination_id):
        state = "held" if held else "on"
    elif preview is not None and preview.status in ("queued", "running"):
        state = "previewing"
    else:
        state = "ready" if fits else "needs_preview"
        if not fits and preview is not None and preview.status == "failed":
            failed = preview.error
    return {"days": days, "time_column": row.time_column if row else None,
            "columns": [c["name"] for c in (known.columns if known else []) if c.get("time")], "state": state,
            "holds": held, "preview": row.preview if fits else None, "preview_at": row.preview_at if fits else None,
            "preview_error": failed, "approved_at": row.approved_at if state in ("on", "held") else None,
            "last_run": None if run is None else LastRun(status=run.status, finished_at=run.finished_at,
                                                         result=run.result or {}, error=run.error)}


@router.get("/tables/{table_ref}/retention", response_model=RetentionOut)
def get_retention(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    ref, place = places.find(db, user, table_ref)
    return _describe(db, user, ref, place)


@router.put("/tables/{table_ref}/retention", response_model=RetentionOut)
def set_retention(table_ref: str, body: RetentionIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Says what is too old. Nothing is deleted by this, and any change ends an earlier approval."""
    ref, place = places.find(db, user, table_ref)
    known = facts.find(db, user.bank_id, place["destination_id"], ref)
    column = body.time_column.lower() if body.time_column else None
    if column and known and column not in [c["name"] for c in known.columns if c.get("time")]:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"{column} is not a date or time column of this table")
    rule, row = _rule(db, user, ref), retention.find(db, user.bank_id, ref)
    if rule is None:  # the limit is kept in the table's rule; upkeep does not start because of it
        rule = TableRule(table_ref=ref, connection_id=place["connection_id"], destination_id=place["destination_id"],
                         upkeep=UpkeepSettings(enabled=False).model_dump(), bank_id=user.bank_id, created_by=user.user_id)
        db.add(rule)
    if row is None:
        row = LakeRetention(table_ref=ref, bank_id=user.bank_id, created_by=user.user_id, preview={})
        db.add(row)
    if rule.retention_days != body.days or row.time_column != column:
        row.approved_at = row.approved_by = row.approved_days = row.approved_destination_id = None
    rule.retention_days, row.time_column = body.days, column
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="retention_change", subject=ref,
                    body={"days": body.days, "time_column": column})
    db.commit()
    return _describe(db, user, ref, place)


@router.post("/tables/{table_ref}/retention/preview", response_model=JobOut, status_code=status.HTTP_202_ACCEPTED)
def start_preview(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Counts the rows that would be deleted now. Changes nothing."""
    ref, place = places.find(db, user, table_ref)
    rule, row = _rule(db, user, ref), retention.find(db, user.bank_id, ref)
    if rule is None or rule.retention_days is None or row is None or not row.time_column:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Choose the number of days and the time column first")
    places.lake(db, user, place)
    job = scheduler.enqueue(db, kind=retention.PREVIEW, bank_id=user.bank_id, table_ref=ref, place=place,
                            settings=scheduler.settings_of(rule) or UpkeepSettings(), priority=50,
                            more=retention.payload(row, rule.retention_days))
    if job is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The rows are already being counted")
    db.commit()
    db.refresh(job)
    return job


@router.post("/tables/{table_ref}/retention/approve", response_model=RetentionOut)
def approve(table_ref: str, body: ApproveIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """From now on rows that are too old are deleted, once a day."""
    ref, place = places.find(db, user, table_ref)
    rule, row = _rule(db, user, ref), retention.find(db, user.bank_id, ref)
    days = rule.retention_days if rule else None
    if not retention.preview_fits(row, days, place["destination_id"]):
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Count the rows first: there is no count for this limit that is "
                                                             "younger than a week")
    if row.preview.get("rows") != body.rows:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The rows were counted again meanwhile. Look at the new number")
    if retention.holds(db, user.bank_id, ref):
        raise HTTPException(status.HTTP_409_CONFLICT, detail="A legal hold touches this table, so no rows may be deleted")
    row.approved_days, row.approved_destination_id = days, place["destination_id"]
    row.approved_by, row.approved_at = user.user_id, datetime.now(timezone.utc)
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="retention_approved", subject=ref,
                    body={"days": days, "time_column": row.time_column, "rows_in_preview": body.rows})
    db.commit()
    return _describe(db, user, ref, place)


@router.post("/tables/{table_ref}/retention/stop", response_model=RetentionOut)
def stop(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Also ends a run that has begun, before its next commit."""
    ref, place = places.find(db, user, table_ref)
    row = retention.find(db, user.bank_id, ref)
    if row is not None and row.approved_at is not None:
        row.approved_at = row.approved_by = row.approved_days = row.approved_destination_id = None
        evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="retention_stopped", subject=ref, body={})
        db.commit()
    return _describe(db, user, ref, place)
