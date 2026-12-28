"""Schema changes seen on the sources, and a record of who looked at them.

A review only records that somebody has seen the change. It does not hold back or apply anything:
the workers follow the source on their own.
"""
import math
from datetime import datetime, timezone
from typing import Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import BaseModel, Field
from sqlalchemy import and_, or_, true
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.auth.scope import in_reach
from app.database import get_db
from app.models.auth import AuditLog
from app.models.connection import Connection, Stream
from app.models.schema_evolution import SchemaChangeEvent
from app.models.source_destination import Source

router = APIRouter()


class SchemaChangeResponse(BaseModel):
    event_id: UUID
    connection_id: Optional[UUID] = None
    connection_name: Optional[str] = None
    source_name: Optional[str] = None
    table_name: str
    schema_name: Optional[str]
    change_type: str
    old_schema: Optional[dict]
    new_schema: dict
    schema_diff: dict
    detected_at: datetime
    detected_by: str
    status: str
    reviewed_at: Optional[datetime]
    reviewed_by: Optional[UUID]
    review_notes: Optional[str]
    is_breaking: bool

    class Config:
        from_attributes = True


class SchemaChangeList(BaseModel):
    schema_changes: List[SchemaChangeResponse]
    total: int
    page: int
    page_size: int
    total_pages: int


class ReviewRequest(BaseModel):
    review_notes: Optional[str] = Field(None, max_length=2000)


def changes_of_connection(db: Session, connection: Connection):
    """Filter for the changes that concern one connection.

    ``SchemaChangeEvent.source_id`` holds the source id, and in older rows the connection id. Source-wide
    rows count only for this connection's tables, and only since it existed.
    """
    of_source = [
        SchemaChangeEvent.source_id == connection.source_id,
        SchemaChangeEvent.table_name.in_(
            db.query(Stream.source_table_name).filter(Stream.connection_id == connection.connection_id)
        ),
    ]
    if connection.created_at is not None:
        of_source.append(SchemaChangeEvent.detected_at >= connection.created_at)
    return or_(SchemaChangeEvent.source_id == connection.connection_id, and_(*of_source))


def _visible(db: Session, user: CurrentUser):
    """Filter for the changes this person may see: a superuser all of them, everybody else their customer's."""
    if user.is_superuser:  # also the changes of sources that are gone
        return true()
    return or_(
        SchemaChangeEvent.source_id.in_(
            db.query(Source.source_id).filter(in_reach(Source, user))),
        SchemaChangeEvent.source_id.in_(
            db.query(Connection.connection_id).filter(in_reach(Connection, user))),
    )


def _response(event: SchemaChangeEvent, sources: Dict[UUID, str], connections: Dict[UUID, str]) -> SchemaChangeResponse:
    out = SchemaChangeResponse.model_validate(event)
    if event.source_id in connections:
        out.connection_id, out.connection_name = event.source_id, connections[event.source_id]
    out.source_name = sources.get(event.source_id)
    return out


def _page(db: Session, query, page: int, page_size: int) -> SchemaChangeList:
    total = query.count()
    events = (query.order_by(SchemaChangeEvent.detected_at.desc())
              .offset((page - 1) * page_size).limit(page_size).all())
    ids = {e.source_id for e in events}
    sources = dict(db.query(Source.source_id, Source.source_name).filter(Source.source_id.in_(ids)).all()) if ids else {}
    connections = dict(db.query(Connection.connection_id, Connection.connection_name)
                       .filter(Connection.connection_id.in_(ids)).all()) if ids else {}
    return SchemaChangeList(
        schema_changes=[_response(e, sources, connections) for e in events], total=total, page=page,
        page_size=page_size, total_pages=max(1, math.ceil(total / page_size)),
    )


@router.get("/events", response_model=SchemaChangeList)
def list_schema_changes(
    status_filter: Optional[str] = Query(None, alias="status"),
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=200),
    db: Session = Depends(get_db),
    user: CurrentUser = Depends(get_current_user),
):
    """Every schema change on this customer's sources, newest first."""
    query = db.query(SchemaChangeEvent).filter(_visible(db, user))
    if status_filter:
        query = query.filter(SchemaChangeEvent.status == status_filter)
    return _page(db, query, page, page_size)


@router.post("/events/{change_id}/review", response_model=SchemaChangeResponse)
def review_schema_change(
    change_id: UUID,
    payload: ReviewRequest,
    db: Session = Depends(get_db),
    user: CurrentUser = Depends(require_permission("connections:update")),
):
    """Records that somebody has seen the change. Nothing is held back or applied by it."""
    event = db.query(SchemaChangeEvent).filter(SchemaChangeEvent.event_id == change_id, _visible(db, user)).first()
    if not event:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Schema change not found")
    if event.status != "pending":
        raise HTTPException(status.HTTP_409_CONFLICT, "This schema change was already reviewed")
    event.status = "reviewed"
    event.reviewed_at = datetime.now(timezone.utc)
    event.reviewed_by = user.user_id
    event.review_notes = payload.review_notes
    db.add(AuditLog(
        user_id=str(user.user_id), username=user.username, action="schema_change.reviewed",
        resource_type="schema_change_event", resource_id=str(change_id), status="success", details={},
    ))
    db.commit()
    db.refresh(event)
    return _response(event, {}, {})


@router.get("/connections/{connection_id}/schema-changes", response_model=SchemaChangeList)
def list_connection_schema_changes(
    connection_id: UUID,
    status_filter: Optional[str] = Query(None, alias="status"),
    page: int = Query(1, ge=1),
    page_size: int = Query(20, ge=1, le=100),
    db: Session = Depends(get_db),
    user: CurrentUser = Depends(get_current_user),
):
    """Schema changes on the tables of one connection, newest first."""
    from app.api.connections import _get_connection_by_id

    connection = _get_connection_by_id(db, connection_id, user, include_relations=False)
    query = db.query(SchemaChangeEvent).filter(changes_of_connection(db, connection))
    if status_filter:
        query = query.filter(SchemaChangeEvent.status == status_filter)
    return _page(db, query, page, page_size)
