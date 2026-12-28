"""The tables of a connection, a page at a time.

Adding, changing and removing a table is in ``app/api/connections.py``.
"""
from __future__ import annotations

from typing import Any, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, Query
from pydantic import BaseModel
from sqlalchemy import func
from sqlalchemy.orm import Session, load_only

from app.api.connections import _get_connection_by_id
from app.auth.dependencies import CurrentUser, get_current_user
from app.database import get_db
from app.models.connection import Stream

router = APIRouter()


class StreamSummary(BaseModel):
    """One table, without the column mapping and transforms: those can be large, and a
    connection can have thousands of tables."""
    stream_id: UUID
    connection_id: UUID
    source_schema_name: Optional[str] = None
    source_table_name: str
    destination_schema_name: Optional[str] = None
    destination_table_name: Optional[str] = None
    is_enabled: bool = True
    primary_keys: Optional[Any] = None

    model_config = {"from_attributes": True}


class StreamListResponse(BaseModel):
    streams: List[StreamSummary]
    total: int
    page: int
    page_size: int
    total_pages: int


@router.get("/connections/{connection_id}/streams", response_model=StreamListResponse)
def list_streams(
    connection_id: UUID,
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=200),
    search: Optional[str] = Query(None, description="Part of the source table name"),
    db: Session = Depends(get_db),
    user: CurrentUser = Depends(get_current_user),
):
    _get_connection_by_id(db, connection_id, user, include_relations=False)
    query = db.query(Stream).filter(Stream.connection_id == connection_id)
    if search:
        query = query.filter(Stream.source_table_name.icontains(search, autoescape=True))
    total = query.with_entities(func.count(Stream.stream_id)).scalar() or 0
    streams = (
        query.options(load_only(
            Stream.stream_id, Stream.connection_id, Stream.source_schema_name, Stream.source_table_name,
            Stream.destination_schema_name, Stream.destination_table_name, Stream.is_enabled, Stream.primary_keys,
        ))
        .order_by(Stream.source_table_name)
        .offset((page - 1) * page_size)
        .limit(page_size)
        .all()
    )
    return StreamListResponse(
        streams=[StreamSummary.model_validate(s) for s in streams], total=total, page=page, page_size=page_size,
        total_pages=(total + page_size - 1) // page_size,
    )
