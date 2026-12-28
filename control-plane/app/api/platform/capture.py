"""Capture: the replication slots on PostgreSQL sources and the log they hold back."""
from __future__ import annotations

from datetime import datetime
from typing import List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends
from pydantic import BaseModel
from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.api.platform.deps import scoped
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.capture import DROPPED, CaptureSlot
from app.models.source_destination import Source
from app.services.platform import capture_server as server
from app.services.platform.capture_slots import LIMIT_BYTES

router = APIRouter()


class SlotOut(BaseModel):
    source_id: UUID
    source_name: str
    slot_name: str
    status: str  # watched | dropping | dropped
    held_bytes: Optional[int]  # empty: not measured, or no slot
    limit_bytes: int
    is_active: Optional[bool]
    wal_status: Optional[str]
    measured_at: Optional[datetime]
    drop_requested_at: Optional[datetime]
    dropped_at: Optional[datetime]
    attempts: int
    next_try_at: Optional[datetime]
    last_error: Optional[str]
    sql_by_hand: Optional[str]


@router.get("/slots", response_model=List[SlotOut])
def list_slots(db: Session = Depends(get_db), user: CurrentUser = Depends(require_permission("connections:read"))):
    """Slots that exist or existed, the ones that hold back the most log first."""
    rows = (scoped(db.query(CaptureSlot, Source), CaptureSlot, user)
            .join(Source, Source.source_id == CaptureSlot.source_id)
            .filter(or_(CaptureSlot.seen_at.isnot(None), CaptureSlot.expected.is_(True)))
            .order_by(CaptureSlot.held_bytes.desc().nullslast(), CaptureSlot.updated_at.desc()).limit(500))
    out = []
    for row, source in rows:
        name = next((s for s in server.slots_of(source.source_id) if s.name == row.slot_name), None)
        out.append(SlotOut(
            source_name=source.source_name, limit_bytes=LIMIT_BYTES,
            sql_by_hand=server.sql_by_hand(source, name) if name and row.status != DROPPED else None,
            **{f: getattr(row, f) for f in (
                "source_id", "slot_name", "status", "held_bytes", "is_active", "wal_status", "measured_at",
                "drop_requested_at", "dropped_at", "attempts", "next_try_at", "last_error")},
        ))
    return out
