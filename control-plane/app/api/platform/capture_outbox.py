"""Outbox tables: what people choose, and the question of the capture worker where an event goes."""
from __future__ import annotations

from typing import List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.api.platform.capture_tables import connection_of
from app.api.platform.deps import worker_token
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.capture_outbox import CaptureOutbox, CaptureOutboxTable
from app.models.connection import Connection, Stream
from app.services.audit_log import record_audit
from app.services.platform import capture_outbox as outbox

router = APIRouter()
internal = APIRouter()


class Settings(BaseModel):
    route_column: str = Field(min_length=1, max_length=255)
    payload_column: str = Field(min_length=1, max_length=255)
    table_prefix: Optional[str] = Field(default=None, max_length=40)  # empty: the table's name and "_"


class OutboxOut(BaseModel):
    stream_id: UUID
    table: str
    settings: Optional[Settings]
    default_prefix: str
    columns: List[str]  # of the source table, to choose from
    not_possible: str
    tables: List[str]  # destination tables that events were sent to


def _stream(connection: Connection, stream_id: UUID) -> Stream:
    for stream in connection.streams:
        if stream.stream_id == stream_id:
            return stream
    raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This connection has no such table.")


@router.get("/connections/{connection_id}/outbox", response_model=List[OutboxOut])
def list_outbox(connection_id: UUID, db: Session = Depends(get_db),
                user: CurrentUser = Depends(require_permission("connections:read"))) -> List[OutboxOut]:
    """Tables of a connection that are read as events, or can be."""
    connection = connection_of(db, connection_id, user)
    streams = [s for s in connection.streams if s.is_enabled]
    chosen = outbox.rows(db, [s.stream_id for s in streams])
    sent = db.query(CaptureOutboxTable).filter(CaptureOutboxTable.connection_id == connection_id).order_by(CaptureOutboxTable.table_name).all()
    out = []
    for s in streams:
        table = outbox.capture_columns.table_of(s)
        row = chosen.get(s.stream_id)
        out.append(OutboxOut(
            stream_id=s.stream_id, table=".".join(p for p in (table.schema, table.name) if p),
            settings=Settings(**outbox.settings_of(row)) if row else None, default_prefix=outbox.default_prefix(s),
            columns=[c["column_name"] for c in outbox.capture_columns.source_columns(connection.source, table.schema, table.name)],
            not_possible=outbox.why_not(connection, s) or "", tables=[t.table_name for t in sent if t.stream_id == s.stream_id]))
    return out


@router.put("/connections/{connection_id}/streams/{stream_id}/outbox", response_model=Settings)
def save_outbox(connection_id: UUID, stream_id: UUID, body: Settings, db: Session = Depends(get_db),
                user: CurrentUser = Depends(require_permission("connections:update"))) -> Settings:
    """Reads a table as events: each new row goes to the table of its kind."""
    connection = connection_of(db, connection_id, user)
    stream = _stream(connection, stream_id)
    prefix = body.table_prefix or outbox.default_prefix(stream)
    if not outbox.PREFIX.match(prefix):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The prefix may have small letters, digits and _, at most 40.")
    try:
        outbox.check(db, connection, stream, body.route_column, body.payload_column)
    except outbox.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    row = db.get(CaptureOutbox, stream_id) or CaptureOutbox(stream_id=stream_id, connection_id=connection_id)
    row.route_column, row.payload_column, row.table_prefix = body.route_column, body.payload_column, prefix
    row.updated_by, row.updated_at = user.user_id, func.now()
    db.add(row)
    record_audit(db, "connection.outbox_set", user=user, resource_type="connection", resource_id=str(connection_id),
                 details={"table": stream.source_table_name, **outbox.settings_of(row)})
    db.commit()
    return Settings(**outbox.settings_of(row))


@router.delete("/connections/{connection_id}/streams/{stream_id}/outbox", status_code=status.HTTP_204_NO_CONTENT, response_class=Response)
def remove_outbox(connection_id: UUID, stream_id: UUID, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(require_permission("connections:update"))) -> Response:
    """The outbox table is copied as a table again. The event tables stay, and stay known to erasure."""
    stream = _stream(connection_of(db, connection_id, user), stream_id)
    db.query(CaptureOutbox).filter(CaptureOutbox.stream_id == stream_id).delete()
    record_audit(db, "connection.outbox_removed", user=user, resource_type="connection", resource_id=str(connection_id),
                 details={"table": stream.source_table_name})
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


class Question(BaseModel):
    connection_id: UUID
    source_schema: str = ""
    source_table: str
    value: str = Field(max_length=2000)


class Answer(BaseModel):
    table: str
    full: bool


@internal.post("/outbox-tables", response_model=Answer, summary="Destination table for one value of an outbox's routing column")
def table_of_event(body: Question, db: Session = Depends(get_db), _token: str = Depends(worker_token)) -> Answer:
    connection = db.query(Connection).filter(Connection.connection_id == body.connection_id).first()
    stream = db.query(Stream).filter(Stream.connection_id == body.connection_id, Stream.source_table_name == body.source_table,
                                     func.coalesce(Stream.source_schema_name, "").in_(["", body.source_schema])).first()
    row = db.get(CaptureOutbox, stream.stream_id) if connection and stream else None
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This table is not read as events.")
    return Answer(**outbox.table_for(db, row, connection, stream, body.value)._asdict())
