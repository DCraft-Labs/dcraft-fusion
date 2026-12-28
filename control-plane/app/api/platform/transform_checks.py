"""Try a change of the steps, keys or columns of a running connection before it is saved."""
from __future__ import annotations

from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy.orm import Session

from app.api.platform.capture_tables import connection_of
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.connection import Stream
from app.models.contracts import TransformCheck
from app.services.audit_log import record_audit
from app.services.platform import transform_checks as checks

router = APIRouter()


class CheckIn(BaseModel):
    """The fields that the request to save would hold; what is left out stays as it is. Without ``stream_id`` the table is new."""
    model_config = ConfigDict(extra="forbid")

    connection_id: UUID
    stream_id: Optional[UUID] = None
    source_schema_name: Optional[str] = Field(None, max_length=255)
    source_table_name: Optional[str] = Field(None, min_length=1, max_length=255)
    destination_schema_name: Optional[str] = Field(None, max_length=255)
    destination_table_name: Optional[str] = Field(None, max_length=255)
    primary_keys: Optional[List[str]] = Field(None, max_length=64)
    cursor_field: Optional[str] = Field(None, max_length=255)
    selected_columns: Optional[List[str]] = Field(None, max_length=4096)
    column_mapping: Optional[Dict[str, str]] = None
    transform_steps: Optional[Dict[str, Any]] = None

    @model_validator(mode="after")
    def _enough(self) -> "CheckIn":
        if self.stream_id is None and not self.source_table_name:
            raise ValueError("Give the table, or a stream of the connection")
        steps = (self.transform_steps or {}).get("transforms") or []
        if not isinstance(steps, list) or len(steps) > 200 or any(not isinstance(s, dict) for s in steps):
            raise ValueError("transform_steps must hold a list of at most 200 steps")
        return self


class FindingOut(BaseModel):
    kind: Literal["refused", "not_tried", "lost_rows", "duplicate_keys", "more_rows", "changed_type", "precision", "empty_values", "readable", "new_column", "other_values"]
    text: str
    asks: bool = Field(description="A person has to say yes to it")
    column: Optional[str]
    rows: int


class CheckOut(BaseModel):
    check_id: Optional[UUID]
    status: Literal["not_needed", "passed", "needs_person", "confirmed", "refused"]
    table_ref: Optional[str] = None
    findings: List[FindingOut] = []
    sample_rows: int = 0


def _out(row: TransformCheck, table_ref: Optional[str] = None) -> CheckOut:
    return CheckOut(check_id=row.check_id, status=row.status, table_ref=table_ref, findings=row.findings, sample_rows=row.sample_rows)


@router.post("", response_model=CheckOut, summary="Try a change on sample rows and say what it does to the copy")
def check(payload: CheckIn, db: Session = Depends(get_db), user: CurrentUser = Depends(require_permission("connections:update"))) -> CheckOut:
    connection = connection_of(db, payload.connection_id, user)
    asked = payload.model_dump(exclude_unset=True, include={"primary_keys", "cursor_field", "selected_columns", "column_mapping", "transform_steps"})
    if payload.stream_id is not None:
        stream = db.query(Stream).filter(Stream.stream_id == payload.stream_id, Stream.connection_id == connection.connection_id).first()
        if stream is None:
            raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This connection has no such table")
    else:
        stream = checks.new_stream(connection, payload.source_schema_name, payload.source_table_name, payload.destination_schema_name, payload.destination_table_name)
    if "transform_steps" in asked or "primary_keys" in asked:
        from app.api.connections import _refuse_lost_steps  # it imports the services, so not at the top

        _refuse_lost_steps(connection.destination, asked.get("transform_steps", stream.transform_overrides), asked.get("primary_keys", stream.primary_keys))
    change = checks.change_of(db, connection, stream, asked, fresh=payload.stream_id is None)
    if change is None:
        return CheckOut(check_id=None, status="not_needed")
    # Rows of the source are read: that is noted, but not which rows. The commit also gives the locks back.
    record_audit(db, "connection.check_change", user=user, resource_type="connection", resource_id=str(connection.connection_id), details={"table": change.table_ref})
    db.commit()
    row = checks.run(db, connection, change, user.user_id)
    db.commit()
    return _out(row, change.table_ref)


@router.post("/{check_id}/confirm", response_model=CheckOut, summary="Say yes to what a check found")
def confirm(check_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(require_permission("connections:update"))) -> CheckOut:
    row = db.query(TransformCheck).filter(TransformCheck.check_id == check_id).with_for_update().first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="There is no such check")
    connection = connection_of(db, row.connection_id, user)
    if row.status == checks.ASKS:
        checks.confirm(db, row, connection, user.user_id)
        record_audit(db, "connection.confirm_change", user=user, resource_type="connection", resource_id=str(row.connection_id),
                     details={"table": f"{row.source_schema}.{row.source_table}", "confirmed": [f["text"] for f in row.findings if f["asks"]]})
        db.commit()
    elif row.status == checks.REFUSED:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="These settings cannot run, so nobody can confirm them.")
    return _out(row)
