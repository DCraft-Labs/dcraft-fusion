"""Capture worker to control plane: how far the first loads of a source are."""
from __future__ import annotations

from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.internal import _verify_worker_token
from app.database import get_db
from app.services.platform import capture_loads

internal = APIRouter()

BIGINT = 2 ** 63 - 1


class TableIn(BaseModel):
    connection_id: UUID
    schema_name: str = Field("", max_length=255)
    table_name: str = Field(..., max_length=255)
    status: Literal["running", "completed", "failed"]
    rows: Optional[int] = Field(None, ge=0, le=BIGINT)
    rows_estimated: Optional[int] = Field(None, ge=0, le=BIGINT)
    tag: Optional[UUID] = None  # of the last reload of this one table, as handed out with the source


class FirstLoadIn(BaseModel):
    reload: Optional[UUID] = None  # as handed out with the source
    error: str = Field("", max_length=2000)
    tables: List[TableIn] = Field(..., max_length=1000)


@internal.post("/sources/{source_id}/first-load", summary="A worker reports the first load of a source")
def report_first_load(
    source_id: UUID,
    payload: FirstLoadIn,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> Dict[str, Any]:
    tables = [capture_loads.TableReport(**{**t.model_dump(), "tag": str(t.tag) if t.tag else None}) for t in payload.tables]
    reload = str(payload.reload) if payload.reload else None
    streams = capture_loads.record_report(db, source_id, reload, payload.error, tables)
    return {"accepted": streams is not None, "streams": streams or 0}
