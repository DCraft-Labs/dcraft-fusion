"""Capture, for people: how gently a source is read, and how long it keeps its log."""
from __future__ import annotations

from datetime import datetime
from typing import Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.capture import CaptureSlot
from app.models.capture_choices import CaptureLog
from app.models.source_destination import Source
from app.services.audit_log import record_audit
from app.services.platform import capture_logs, capture_slots, capture_source_settings as own, capture_table_checks as checks

router = APIRouter()


class ReadingIn(BaseModel):
    page_pause_ms: int = Field(0, ge=0, le=30_000, description="Pause after every page of a load")
    slow_page_ms: Optional[int] = Field(None, ge=50, le=600_000, description="A page that takes this long is followed by a pause of the same length")
    slot_limit_bytes: Optional[int] = Field(None, ge=capture_slots.GB, le=2 ** 60, description="PostgreSQL: give up the slot over this much log")
    spill_alert_bytes: Optional[int] = Field(None, ge=1024 ** 2, le=2 ** 60, description="PostgreSQL 14+: warn when large transactions make the server write this much to disk")


class ReadingOut(BaseModel):
    page_pause_ms: int
    slow_page_ms: Optional[int]
    slot_limit_bytes: Optional[int]
    no_slot_limit: str = ""  # why there cannot be one
    spill_alert_bytes: Optional[int] = None
    can_warn_of_spill: bool = False  # PostgreSQL
    log: str  # how long the source keeps its log, in words
    kept_seconds: Optional[int] = None
    left_seconds: Optional[int] = None
    read_until: Optional[datetime] = None
    held_bytes: Optional[int] = None  # PostgreSQL
    given_up_at: Optional[datetime] = None  # PostgreSQL: the slot was given up, and nothing is read


class TableName(BaseModel):
    schema_name: str = Field("", max_length=255)
    table_name: str = Field(min_length=1, max_length=255)


class ChecksIn(BaseModel):
    tables: List[TableName] = Field(max_length=5000)


class ChecksOut(BaseModel):
    problems: List[Dict[str, str]]  # table, problem
    text: str = ""
    sql: str = ""  # what the owner of the tables runs
    not_checked: str = ""  # why this could not be checked


def _source(db: Session, source_id: UUID, user: CurrentUser) -> Source:
    from app.api.sources import _get_source_by_id  # it imports the services, so not at the top

    return _get_source_by_id(db, source_id, user)


def _shown(db: Session, source: Source) -> ReadingOut:
    row, saved = db.get(CaptureLog, source.source_id), own.of(db, source.source_id)
    slots = db.query(CaptureSlot).filter(CaptureSlot.source_id == source.source_id).all()
    return ReadingOut(
        page_pause_ms=saved.page_pause_ms, slow_page_ms=saved.slow_page_ms, slot_limit_bytes=saved.slot_limit_bytes,
        no_slot_limit=own.why_no_limit(source) or "", spill_alert_bytes=saved.spill_alert_bytes, can_warn_of_spill=capture_slots.is_postgres(source), log=capture_logs.describe(db, source),
        kept_seconds=row.kept_seconds if row else None, left_seconds=capture_logs.left(row) if row else None, read_until=row.read_until if row else None,
        held_bytes=max((s.held_bytes for s in slots if s.held_bytes is not None), default=None),
        given_up_at=max((s.given_up_at for s in slots if s.given_up_at is not None), default=None))


@router.get("/sources/{source_id}/reading", response_model=ReadingOut)
def read_settings(source_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(require_permission("sources:read"))) -> ReadingOut:
    return _shown(db, _source(db, source_id, user))


@router.put("/sources/{source_id}/reading", response_model=ReadingOut)
def change_settings(source_id: UUID, body: ReadingIn, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(require_permission("sources:update"))) -> ReadingOut:
    source = _source(db, source_id, user)
    if body.slot_limit_bytes is not None and (reason := own.why_no_limit(source)):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=reason)
    if body.spill_alert_bytes is not None and not capture_slots.is_postgres(source):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Only PostgreSQL says how much of a large transaction it wrote to disk.")
    own.save(db, source_id, body.model_dump(), user.user_id)
    record_audit(db, "source.reading", user=user, resource_type="source", resource_id=str(source_id), details=body.model_dump())
    db.commit()
    db.expire_all()
    return _shown(db, _source(db, source_id, user))


@router.post("/sources/{source_id}/table-checks", response_model=ChecksOut)
def check_tables(source_id: UUID, body: ChecksIn, db: Session = Depends(get_db),
                 user: CurrentUser = Depends(require_permission("sources:read"))) -> ChecksOut:
    """Says which of these tables would stop the source, before they are copied. Changes nothing."""
    source = _source(db, source_id, user)
    if not checks.applies(source) or not body.tables:
        return ChecksOut(problems=[])
    try:
        found = checks.look(source, sorted({(t.schema_name, t.table_name) for t in body.tables}))
    except Exception:  # the text of the driver can hold the login
        return ChecksOut(problems=[], not_checked="The tables could not be checked, because the source cannot be reached.")
    return ChecksOut(problems=[{"table": p.table, "problem": p.problem} for p in found], text=checks.in_words(found, with_sql=False), sql=checks.lines_of(found))
