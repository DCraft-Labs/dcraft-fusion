"""Storage classes: what a table's files cost, and moving old ones to a cheaper class (included by ``upkeep``)."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Literal, Optional

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform import upkeep_places as places
from app.api.platform.deps import actor, scoped
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.platform import PlatformJob
from app.schemas.platform import JobOut, Strict, UpkeepSettings
from app.services.platform import evidence, upkeep_catalogs as catalogs, upkeep_cold as cold
from app.services.platform import upkeep_facts as facts, upkeep_scheduler as scheduler
from app.services.platform.upkeep_models import LakeColdStorage

router = APIRouter()
can_write = require_permission("platform:write")


class Choice(BaseModel):
    name: str
    min_days: int  # charged at least
    prices: Dict[str, float]


class StorageOut(BaseModel):
    refused: Optional[str] = None  # why the class of this table's files cannot be changed
    provider: Optional[str] = None  # s3, gcs or azure
    measured_at: Optional[datetime] = None  # empty until the files were counted
    currency: str
    price_per_gb_month: Optional[float]
    classes: List[Dict[str, Any]] = []
    choices: List[Choice] = []
    proposal: Optional[Dict[str, Any]] = None
    days: Optional[int] = None
    storage_class: Optional[str] = None
    state: Literal["off", "needs_preview", "previewing", "ready", "on"] = "off"
    preview: Optional[Dict[str, Any]] = None
    preview_at: Optional[datetime] = None
    preview_error: Optional[str] = None
    approved_at: Optional[datetime] = None
    last_run: Optional[Dict[str, Any]] = None


class StorageIn(Strict):
    days: Optional[int] = Field(None, ge=1, le=36500)  # empty: no rule
    storage_class: Optional[str] = Field(None, max_length=40)


class ApproveIn(Strict):
    files: int  # as the preview said: whoever approves has seen the number


def _last(db: Session, user: CurrentUser, ref: str, place: Dict[str, Any], kind: str) -> Optional[PlatformJob]:
    return (scoped(db.query(PlatformJob), PlatformJob, user)
            .filter(PlatformJob.module == "upkeep", PlatformJob.kind == kind, PlatformJob.table_ref == ref,
                    PlatformJob.destination_id == place["destination_id"]).order_by(PlatformJob.created_at.desc()).first())


def _refusal(db: Session, user: CurrentUser, place: Dict[str, Any], known: Any) -> Optional[str]:
    try:
        refused = catalogs.refusal(places.lake(db, user, place)["catalog"], cold.RUN)
    except HTTPException as exc:
        return str(exc.detail)
    if refused is None and known is not None and known.storage_at and not (known.storage or {}).get("provider"):
        return "This storage has no storage classes"
    return refused


def _describe(db: Session, user: CurrentUser, ref: str, place: Dict[str, Any]) -> Dict[str, Any]:
    known = facts.find(db, user.bank_id, place["destination_id"], ref)
    row, options = cold.find(db, user.bank_id, place["destination_id"], ref), facts.options(db, user.bank_id)
    provider = ((known.storage if known else None) or {}).get("provider")
    refused = _refusal(db, user, place, known)
    counting, run = _last(db, user, ref, place, cold.PREVIEW), _last(db, user, ref, place, cold.RUN)
    fits, failed = cold.preview_fits(row), None
    if row is None or not row.after_days:
        state = "off"
    elif cold.approved(row):
        state = "on"
    elif counting is not None and counting.status in ("queued", "running"):
        state = "previewing"
    else:
        state = "ready" if fits else "needs_preview"
        if not fits and counting is not None and counting.status == "failed":
            failed = counting.error
    preview = None
    if fits:
        seen = row.preview
        preview = {**seen, **cold.estimate(int(seen.get("files") or 0), int(seen.get("bytes") or 0), row.storage_class, options)}
    found = cold.proposal(known, row) if refused is None else None
    return {"refused": refused, "provider": provider, "measured_at": known.storage_at if known else None,
            "currency": options["currency"], "price_per_gb_month": options["price_per_gb_month"],
            "classes": cold.by_class(known, options),
            "choices": [Choice(name=name, min_days=days, prices=options["classes"].get(name, {}))
                        for name, days in cold.CHOICES.get(provider or "", {}).items()],
            "proposal": found and {**found, **cold.estimate(found["files"], found["bytes"], found["storage_class"], options)},
            "days": row.after_days if row else None, "storage_class": row.storage_class if row else None, "state": state,
            "preview": preview, "preview_at": row.preview_at if fits else None, "preview_error": failed,
            "approved_at": row.approved_at if state == "on" else None,
            "last_run": None if run is None else {"status": run.status, "finished_at": run.finished_at, "result": run.result or {},
                                                  "error": run.error}}


def _open(db: Session, user: CurrentUser, table_ref: str) -> tuple[str, Dict[str, Any], Any]:
    ref, place = places.find(db, user, table_ref)
    refused = _refusal(db, user, place, facts.find(db, user.bank_id, place["destination_id"], ref))
    if refused:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=refused)
    return ref, place, cold.find(db, user.bank_id, place["destination_id"], ref)


@router.get("/tables/{table_ref}/storage", response_model=StorageOut)
def get_storage(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    ref, place = places.find(db, user, table_ref)
    return _describe(db, user, ref, place)


@router.put("/tables/{table_ref}/storage", response_model=StorageOut)
def set_storage(table_ref: str, body: StorageIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Says which files are old and where they belong. Nothing moves by this, and any change ends an earlier approval."""
    ref, place, row = _open(db, user, table_ref)
    known = facts.find(db, user.bank_id, place["destination_id"], ref)
    if (body.days is None) != (body.storage_class is None):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Choose both the number of days and the storage class")
    choices = cold.CHOICES.get(((known.storage if known else None) or {}).get("provider") or "", {})
    if body.storage_class and body.storage_class not in choices:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY,
                            detail=f"Choose one of {', '.join(choices)}" if choices else "Count the files first: the storage is not known yet")
    if row is None:
        row = LakeColdStorage(table_ref=ref, destination_id=place["destination_id"], bank_id=user.bank_id, created_by=user.user_id, preview={})
        db.add(row)
    if (row.after_days, row.storage_class) != (body.days, body.storage_class):
        row.approved_at = row.approved_by = row.approved_days = row.approved_class = None
    row.after_days, row.storage_class = body.days, body.storage_class
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="cold_change", subject=ref,
                    body={"days": body.days, "class": body.storage_class})
    db.commit()
    return _describe(db, user, ref, place)


@router.post("/tables/{table_ref}/storage/preview", response_model=JobOut, status_code=status.HTTP_202_ACCEPTED)
def start_preview(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Counts the files that would move now. Moves nothing."""
    ref, place, row = _open(db, user, table_ref)
    if row is None or not row.after_days:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Choose the number of days and the storage class first")
    job = scheduler.enqueue(db, kind=cold.PREVIEW, bank_id=user.bank_id, table_ref=ref, place=place,
                            settings=scheduler.settings_of(place["rule"]) or UpkeepSettings(), priority=50, more=cold.payload(row))
    if job is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The files are already being counted")
    db.commit()
    db.refresh(job)
    return job


@router.post("/tables/{table_ref}/storage/approve", response_model=StorageOut)
def approve(table_ref: str, body: ApproveIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """From now on old files move, once a day."""
    ref, place, row = _open(db, user, table_ref)
    if not cold.preview_fits(row):
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Count the files first: there is no count for this rule that is "
                                                             "younger than a week")
    if row.preview.get("files") != body.files:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The files were counted again meanwhile. Look at the new number")
    row.approved_days, row.approved_class = row.after_days, row.storage_class
    row.approved_by, row.approved_at = user.user_id, datetime.now(timezone.utc)
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="cold_approved", subject=ref,
                    body={"days": row.after_days, "class": row.storage_class, "files_in_preview": body.files})
    db.commit()
    return _describe(db, user, ref, place)


@router.post("/tables/{table_ref}/storage/stop", response_model=StorageOut)
def stop(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Also ends a run that has begun. Files that have moved stay where they are."""
    ref, place = places.find(db, user, table_ref)
    row = cold.find(db, user.bank_id, place["destination_id"], ref)
    if row is not None and row.approved_at is not None:
        row.approved_at = row.approved_by = row.approved_days = row.approved_class = None
        evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="cold_stopped", subject=ref, body={})
        db.commit()
    return _describe(db, user, ref, place)
