"""Capture, for the workers: what the source says about its columns."""
from __future__ import annotations

from typing import Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform.deps import worker_token
from app.database import get_db
from app.models.source_destination import Source
from app.services.platform import capture_logs, capture_renames


internal = APIRouter(dependencies=[Depends(worker_token)])


class TableColumnsIn(BaseModel):
    schema_name: str = Field("", max_length=255)
    table_name: str = Field(min_length=1, max_length=255)
    column_ids: Dict[str, int] = Field(min_length=1, max_length=5000)


class LogIn(BaseModel):
    read_until_ms: int = Field(gt=0, lt=10 ** 14)
    kept_seconds: Optional[int] = Field(None, ge=0)
    note: Optional[str] = Field(None, max_length=1000)


class ColumnsIn(BaseModel):
    tables: List[TableColumnsIn] = Field(max_length=10000)


def _known(db: Session, source_id: UUID) -> None:
    if db.query(Source.source_id).filter(Source.source_id == source_id).first() is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Source not found")


@internal.post("/sources/{source_id}/table-columns", summary="The numbers that the source gives its columns")
def note_columns(source_id: UUID, body: ColumnsIn, db: Session = Depends(get_db)) -> Dict[str, int]:
    """They stay when a column gets another name. Send them before the column list is registered."""
    _known(db, source_id)
    # In one order, so that two workers that report at once cannot wait for each other
    renamed = [capture_renames.note_ids(db, source_id, t.schema_name, t.table_name, t.column_ids)
               for t in sorted(body.tables, key=lambda t: (t.schema_name, t.table_name))]
    db.commit()
    return {"renamed": sum(len(r) for r in renamed)}


@internal.post("/sources/{source_id}/log-status", status_code=status.HTTP_202_ACCEPTED, summary="Up to what time the log of a source is read")
def note_log(source_id: UUID, body: LogIn, db: Session = Depends(get_db)) -> Dict[str, bool]:
    """A reader that knows how long its source keeps the log says that too; the others are asked by the control plane."""
    _known(db, source_id)
    capture_logs.note(db, source_id, body.read_until_ms, body.kept_seconds, body.note)
    db.commit()
    return {"ok": True}
