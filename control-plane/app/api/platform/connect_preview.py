"""Preview of transform steps, for a connection that exists and for one that is being made."""
from __future__ import annotations

from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, require_permission
from app.auth.scope import in_reach
from app.database import get_db
from app.models.connection import Connection, Stream
from app.models.source_destination import Destination, Source
from app.services.audit_log import record_audit
from app.services.platform import capture_columns, step_preview

router = APIRouter()


class PreviewIn(BaseModel):
    """Either a connection, or a source and a destination. With ``stream_id`` everything left out is taken from that table of the connection."""

    model_config = ConfigDict(extra="forbid")

    connection_id: Optional[UUID] = None
    stream_id: Optional[UUID] = None
    source_id: Optional[UUID] = None
    destination_id: Optional[UUID] = None
    source_schema_name: Optional[str] = Field(None, max_length=255)
    source_table_name: Optional[str] = Field(None, min_length=1, max_length=255)
    primary_keys: Optional[List[str]] = Field(None, max_length=64)
    cursor_field: Optional[str] = Field(None, max_length=255)
    selected_columns: Optional[List[str]] = Field(None, max_length=4096, description="Columns that are copied. Null: all")
    column_mapping: Optional[Dict[str, str]] = Field(None, description="Names at the source to names at the destination")
    transform_steps: Optional[Dict[str, Any]] = Field(None, description='As in a stream: {"transforms": [...]}')
    limit: int = Field(20, ge=1, le=step_preview.MOST_ROWS)

    @model_validator(mode="after")
    def _enough(self) -> "PreviewIn":
        if self.connection_id is None and (self.source_id is None or self.destination_id is None):
            raise ValueError("Give a connection, or a source and a destination")
        if self.stream_id is None and not self.source_table_name:
            raise ValueError("Give the table, or a stream of the connection")
        steps = (self.transform_steps or {}).get("transforms", [])
        if not isinstance(steps, list) or len(steps) > 200 or any(not isinstance(s, dict) for s in steps):
            raise ValueError("transform_steps must hold a list of at most 200 steps")
        return self


class PreviewColumn(BaseModel):
    name: str
    type_before: Optional[str]
    type_after: Optional[str]
    change: Literal["same", "type", "added", "removed"]


class PreviewRow(BaseModel):
    before: Dict[str, Any]
    after: Optional[Dict[str, Any]] = Field(description="Null when the row would not be written")
    error: Optional[str]
    changed: List[str]
    misfits: List[str]


class Finding(BaseModel):
    kind: Literal["set_aside", "duplicate_keys", "keys_changed", "misfits", "child_table"]
    count: int
    rows: List[int] = Field(description="Places in rows, at most 20")
    text: str


class Counts(BaseModel):
    read: int
    stored: int = Field(description="Rows that would be at the destination; less than read when keys repeat or rows are set aside")
    set_aside: int
    changed: int


class PreviewOut(BaseModel):
    refused: Optional[str] = Field(description="Why the steps cannot run at all. A connection with them would stop")
    keys: List[str]
    columns: List[PreviewColumn]
    rows: List[PreviewRow]
    findings: List[Finding]
    counts: Counts
    complete: bool = Field(description="False when the source was too slow to give as many rows as asked")


def _mine(db: Session, user: CurrentUser, model: Any, key: Any, value: Optional[UUID], name: str) -> Any:
    if (found := db.query(model).filter(key == value, in_reach(model, user), model.is_deleted.is_(False)).first()) is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=f"{name} not found")
    return found


@router.post("/preview", response_model=PreviewOut, summary="Try transform steps on a few rows without writing anything")
def preview_steps(payload: PreviewIn, response: Response, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(require_permission("connections:update"))) -> Dict[str, Any]:
    """Reads up to 100 rows of the source table and sends them through the program that would write them."""
    source_id, destination_id, stream = payload.source_id, payload.destination_id, None
    if payload.connection_id is not None:
        conn = _mine(db, user, Connection, Connection.connection_id, payload.connection_id, "Connection")
        source_id, destination_id = conn.source_id, conn.destination_id
        if payload.stream_id is not None:
            stream = db.query(Stream).filter(Stream.stream_id == payload.stream_id, Stream.connection_id == conn.connection_id).first()
    if payload.stream_id is not None and stream is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This connection has no such table")
    source = _mine(db, user, Source, Source.source_id, source_id, "Source")
    dest = _mine(db, user, Destination, Destination.destination_id, destination_id, "Destination")
    given = payload.model_fields_set
    steps = payload.transform_steps if stream is None or "transform_steps" in given else stream.transform_overrides
    saved = capture_columns.applied(db, [stream.stream_id]).get(stream.stream_id) if stream else None
    try:
        choice = capture_columns.clean(payload.selected_columns if saved is None or "selected_columns" in given else saved.columns,
                                       payload.column_mapping if saved is None or "column_mapping" in given else saved.renames)
    except capture_columns.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    table = step_preview.Table(
        columns=choice.columns, renames=choice.renames,
        schema=(stream.source_schema_name if stream else payload.source_schema_name) or "",
        name=stream.source_table_name if stream else payload.source_table_name,
        keys=(payload.primary_keys if stream is None or "primary_keys" in given else stream.primary_keys) or (),
        cursor=payload.cursor_field if stream is None or "cursor_field" in given else stream.cursor_field)
    # Somebody saw rows of the source: that is noted, but not which rows
    record_audit(db, "connection.preview_steps", user=user, resource_type="source", resource_id=str(source.source_id),
                 details={"table": f"{table.schema}.{table.name}", "limit": payload.limit})
    db.commit()
    response.headers["Cache-Control"] = "no-store"
    try:
        return step_preview.run(source, dest, table, (steps or {}).get("transforms") or [], payload.limit)
    except step_preview.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc)) from exc
    except step_preview.NoPreview as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
