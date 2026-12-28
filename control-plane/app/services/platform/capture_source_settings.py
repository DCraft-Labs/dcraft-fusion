"""How gently a source is read, and how much log its slot may hold back."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, Optional, Sequence
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.config import settings
from app.models.capture_choices import CaptureSourceSettings
from app.models.source_destination import Source
from app.services.platform import capture_slots
from app.services.platform.capture_loads import kind_of

NOTHING = CaptureSourceSettings(page_pause_ms=0, slow_page_ms=None, slot_limit_bytes=None, spill_alert_bytes=None)


def all_of(db: Session, source_ids: Sequence[UUID]) -> Dict[UUID, CaptureSourceSettings]:
    return {r.source_id: r for r in db.query(CaptureSourceSettings).filter(CaptureSourceSettings.source_id.in_(source_ids))}


def of(db: Session, source_id: UUID) -> CaptureSourceSettings:
    return all_of(db, [source_id]).get(source_id, NOTHING)


def why_no_limit(source: Source) -> Optional[str]:
    if not capture_slots.is_postgres(source):
        return "Only PostgreSQL keeps its log until it was read."
    if not settings.capture_loads_type(kind_of(source)):
        return "This needs a capture worker that also does the first copy (setting CAPTURE_FIRST_LOAD): without its log a source has to be loaded again."
    return None


def save(db: Session, source_id: UUID, values: Dict[str, Any], user_id: Optional[UUID]) -> None:
    """The caller commits. A running source begins again with the new values within a minute; a load goes on where it was."""
    values = {**values, "updated_at": datetime.now(timezone.utc), "updated_by": user_id}
    db.execute(pg_insert(CaptureSourceSettings).values(source_id=source_id, **values).on_conflict_do_update(index_elements=["source_id"], set_=values))
