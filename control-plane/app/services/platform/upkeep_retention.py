"""Rows older than a table's limit leave it, once a person has seen how many and said yes.

``table_rules.retention_days`` is the limit. What tells the age of a row, the last preview and the approval
are in ``lake_retention``. A change of days, column or destination ends the approval. ``lakeops`` asks
``allowed`` before every commit, so a legal hold or a click on "stop" also ends a run that has begun.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.models.platform import LegalHold, ModuleSetting, PlatformJob, TableRule
from app.services.platform.upkeep_models import LakeRetention, LakeTableHistory

RUN, PREVIEW = "retention", "retention_preview"
EVERY = timedelta(days=1)
PREVIEW_COUNTS_FOR = timedelta(days=7)


def owned(query, model, bank_id: Optional[UUID]):
    return query.filter(model.bank_id.is_(None) if bank_id is None else model.bank_id == bank_id)


def _now() -> datetime:
    return datetime.now(timezone.utc)


def before(days: int, now: Optional[datetime] = None) -> datetime:
    """Rows with an earlier time are too old. Whole days in UTC."""
    return (now or _now()).replace(hour=0, minute=0, second=0, microsecond=0) - timedelta(days=days)


def find(db: Session, bank_id: Optional[UUID], table_ref: str) -> Optional[LakeRetention]:
    return owned(db.query(LakeRetention), LakeRetention, bank_id).filter(LakeRetention.table_ref == table_ref).first()


def payload(row: LakeRetention, days: int) -> Dict[str, Any]:
    return {"time_column": row.time_column, "days": days, "before": before(days).isoformat()}


def approved(row: Optional[LakeRetention], days: Optional[int], destination_id: Optional[UUID]) -> bool:
    return bool(row and row.approved_at and row.time_column and days and row.approved_days == days
                and destination_id and row.approved_destination_id == destination_id)


def preview_fits(row: Optional[LakeRetention], days: Optional[int], destination_id: Optional[UUID],
                 now: Optional[datetime] = None) -> bool:
    """Whether the last preview shows what an approval would switch on now."""
    seen = (row.preview if row else None) or {}
    return bool(row and row.preview_at and days and (now or _now()) - row.preview_at < PREVIEW_COUNTS_FOR
                and seen.get("days") == days and seen.get("time_column") == row.time_column
                and seen.get("destination_id") == str(destination_id))


def holds(db: Session, bank_id: Optional[UUID], table_ref: str) -> List[LegalHold]:
    """Every active legal hold that touches the table. One person's hold also blocks the whole table, because
    nobody but the hold knows which rows are theirs."""
    at = _now()
    return (owned(db.query(LegalHold), LegalHold, bank_id)
            .filter(LegalHold.released_at.is_(None), LegalHold.starts_at <= at,
                    or_(LegalHold.ends_at.is_(None), LegalHold.ends_at > at),
                    or_(LegalHold.table_ref.is_(None), LegalHold.table_ref == table_ref)).all())


def allowed(db: Session, job_id: UUID) -> Tuple[bool, str]:
    """For a running job. Anything unclear is a no."""
    job = db.query(PlatformJob).filter(PlatformJob.job_id == job_id).first()
    if job is None or job.kind != RUN or job.status != "running":
        return False, "this job is not running"
    module = owned(db.query(ModuleSetting), ModuleSetting, job.bank_id).filter(ModuleSetting.module == "upkeep").first()
    if module is None or not module.enabled:
        return False, "the upkeep module was switched off"
    ref = _table_of(db, job)
    rule = owned(db.query(TableRule), TableRule, job.bank_id).filter(TableRule.table_ref == ref).first()
    row = find(db, job.bank_id, ref)
    days = rule.retention_days if rule else None
    asked = job.payload or {}
    if not approved(row, days, job.destination_id) or asked.get("days") != days or asked.get("time_column") != row.time_column:
        return False, "the limit was changed or switched off"
    if holds(db, job.bank_id, ref):
        return False, "a legal hold touches this table"
    return True, ""


def _table_of(db: Session, job: PlatformJob) -> str:
    """The limit of a table also holds for its history."""
    if job.table_ref.endswith("_history"):
        ref = job.table_ref.removesuffix("_history")
        if owned(db.query(LakeTableHistory), LakeTableHistory, job.bank_id).filter(
                LakeTableHistory.table_ref == ref, LakeTableHistory.destination_id == job.destination_id).first():
            return ref
    return job.table_ref


def save_preview(db: Session, job: PlatformJob, preview: Dict[str, Any]) -> None:
    row = find(db, job.bank_id, job.table_ref)
    if row is not None:
        row.preview = {**preview, "job_id": str(job.job_id), "destination_id": str(job.destination_id)}
        row.preview_at = _now()


def limits(db: Session, bank_id: Optional[UUID]) -> Dict[str, Dict[str, Any]]:
    """Where rows are being deleted by age: ``{table_ref: {time_column, days, before}}``. A comparison of source and
    lake must leave out source rows whose time lies before ``before``, or before the same moment two days later,
    because a run may be up to two days late."""
    rules = {r.table_ref: r for r in owned(db.query(TableRule), TableRule, bank_id)
             .filter(TableRule.retention_days.isnot(None))}
    out = {}
    for row in owned(db.query(LakeRetention), LakeRetention, bank_id).filter(LakeRetention.approved_at.isnot(None)):
        rule = rules.get(row.table_ref)
        if rule and approved(row, rule.retention_days, row.approved_destination_id):
            out[row.table_ref] = payload(row, rule.retention_days)
    return out
