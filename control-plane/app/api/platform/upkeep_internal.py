"""Routes for the upkeep jobs of ``lakeops``. Included by ``lake_internal``, which checks the worker token."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.database import get_db
from app.models.platform import PlatformJob
from app.services.platform import upkeep_cold as cold, upkeep_destinations as destinations
from app.services.platform import upkeep_facts as facts, upkeep_retention as retention
from app.services.platform.upkeep_copies import HISTORY

router = APIRouter()


class WasteIn(BaseModel):
    destination_id: UUID
    bank_id: Optional[UUID] = None
    table_ref: str = Field(max_length=512)
    current_bytes: int
    old_bytes: int
    old_files: int
    unused_bytes: int
    unused_files: int
    waiting_bytes: int
    other_bytes: int
    small_bytes: int
    storage: Optional[Dict[str, Any]] = None  # by storage class; empty where the storage has none


@router.post("/waste", status_code=status.HTTP_204_NO_CONTENT)
def save_waste(payload: WasteIn, db: Session = Depends(get_db)) -> Response:
    values = payload.model_dump(exclude={"destination_id", "bank_id", "table_ref", "storage"})
    now = datetime.now(timezone.utc)
    facts.save(db, payload.bank_id, payload.destination_id, payload.table_ref, waste=values, waste_at=now,
               storage=payload.storage or {}, storage_at=now)
    place = destinations.lake_tables(db, payload.bank_id).get(payload.table_ref.removesuffix(HISTORY)) or {}
    if place.get("destination_id") == payload.destination_id:
        cold.tell_offline(db, place["connection_id"], payload.table_ref, payload.storage)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


class PreviewIn(BaseModel):
    job_id: UUID
    preview: Dict[str, Any]


@router.post("/retention/preview", status_code=status.HTTP_204_NO_CONTENT)
def save_preview(payload: PreviewIn, db: Session = Depends(get_db)) -> Response:
    job = db.query(PlatformJob).filter(PlatformJob.job_id == payload.job_id).first()
    if job is None or job.kind != retention.PREVIEW or job.status != "running":
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This job is not running")
    retention.save_preview(db, job, payload.preview)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.get("/retention/allowed")
def may_delete(job_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    ok, reason = retention.allowed(db, job_id)
    return {"allowed": ok, "reason": reason}


@router.post("/cold/preview", status_code=status.HTTP_204_NO_CONTENT)
def save_cold_preview(payload: PreviewIn, db: Session = Depends(get_db)) -> Response:
    job = db.query(PlatformJob).filter(PlatformJob.job_id == payload.job_id).first()
    if job is None or job.kind != cold.PREVIEW or job.status != "running":
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This job is not running")
    cold.save_preview(db, job, payload.preview)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.get("/cold/allowed")
def may_move(job_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    ok, reason = cold.allowed(db, job_id)
    return {"allowed": ok, "reason": reason}


class ColumnIn(BaseModel):
    name: str
    time: bool
    sortable: bool


def save_facts(db: Session, bank_id: Optional[UUID], destination_id: UUID, table_ref: str, columns: List[ColumnIn],
               key_columns: List[str], notes: List[str], sequence: int) -> None:
    now = datetime.now(timezone.utc)
    before = facts.find(db, bank_id, destination_id, table_ref)
    facts.save(db, bank_id, destination_id, table_ref, columns=[c.model_dump() for c in columns], key_columns=key_columns,
               notes=notes, positions=facts.next_positions(before.positions if before else [], sequence, now))
