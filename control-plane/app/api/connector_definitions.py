"""The connectors this product offers. They come with a release, so they are read-only here."""
from fastapi import APIRouter, Depends, HTTPException, status, Query
from sqlalchemy.orm import Session
from sqlalchemy import and_, func, or_, select
from typing import Optional
from uuid import UUID

from app.database import get_db
from app.models.connector import ConnectorDefinition
from app.models.source_destination import Source, Destination
from app.schemas.connector import ConnectorDefinitionListResponse, ConnectorDefinitionResponse
from app.auth.dependencies import CurrentUser, get_current_user
from app.auth.scope import in_reach
from app.services.supported_connectors import QUERY_HISTORY, SUPPORTED


router = APIRouter()


# ============================================================================
# Connector Definition Endpoints
# ============================================================================

@router.get("", response_model=ConnectorDefinitionListResponse)
async def list_connector_definitions(
    category: Optional[str] = Query(None, description="Filter by category: source or destination"),
    connector_type: Optional[str] = Query(None, description="Filter by connector type"),
    supports_cdc: Optional[bool] = Query(None, description="Filter by CDC support"),
    is_active: Optional[bool] = Query(True, description="Filter by active status"),
    search: Optional[str] = Query(None, description="Search in connector name"),
    page: int = Query(1, ge=1, description="Page number"),
    page_size: int = Query(50, ge=1, le=100, description="Page size"),
    db: Session = Depends(get_db),
    current_user: CurrentUser = Depends(get_current_user),
):
    """
    List all available connector definitions.
    
    Returns system-wide list of supported source and destination connectors
    with filtering, search, and pagination.
    """
    stmt = select(ConnectorDefinition).where(or_(*(
        and_(ConnectorDefinition.category == kind, ConnectorDefinition.connector_type.in_(types))
        for kind, types in SUPPORTED.items()
    ), ConnectorDefinition.connector_type.in_(QUERY_HISTORY if connector_type in QUERY_HISTORY else ())))
    
    # Apply filters
    if category:
        stmt = stmt.where(ConnectorDefinition.category == category)
    if connector_type:
        stmt = stmt.where(ConnectorDefinition.connector_type == connector_type)
    if supports_cdc is not None:
        stmt = stmt.where(ConnectorDefinition.supports_cdc == supports_cdc)
    if is_active is not None:
        stmt = stmt.where(ConnectorDefinition.is_active == is_active)
    if search:
        stmt = stmt.where(
            or_(
                ConnectorDefinition.connector_name.ilike(f"%{search}%"),
                ConnectorDefinition.connector_type.ilike(f"%{search}%"),
            )
        )
    
    # Get total count
    count_stmt = select(func.count()).select_from(stmt.subquery())
    total = db.execute(count_stmt).scalar()
    
    # Apply pagination
    stmt = stmt.offset((page - 1) * page_size).limit(page_size)
    stmt = stmt.order_by(ConnectorDefinition.connector_name)

    # Execute query
    result = db.execute(stmt)
    connectors = result.scalars().all()

    # Compute usage_count (sources + destinations) per connector in one query
    # so the UI "Used by: N" badge is correct without N follow-up calls.
    connector_ids = [c.connector_id for c in connectors]
    usage_by_connector: dict = {}
    if connector_ids:
        source_counts = db.execute(
            select(Source.connector_definition_id, func.count(Source.source_id))
            .where(
                Source.connector_definition_id.in_(connector_ids),
                Source.is_deleted == False,
                in_reach(Source, current_user),
            )
            .group_by(Source.connector_definition_id)
        ).all()
        dest_counts = db.execute(
            select(Destination.connector_definition_id, func.count(Destination.destination_id))
            .where(
                Destination.connector_definition_id.in_(connector_ids),
                Destination.is_deleted == False,
                in_reach(Destination, current_user),
            )
            .group_by(Destination.connector_definition_id)
        ).all()
        for cid, cnt in source_counts:
            usage_by_connector[cid] = usage_by_connector.get(cid, 0) + cnt
        for cid, cnt in dest_counts:
            usage_by_connector[cid] = usage_by_connector.get(cid, 0) + cnt

    # Build response dicts with usage_count attached (the ORM model doesn't
    # carry the field, so we construct the response explicitly).
    response_connectors = []
    for c in connectors:
        data = ConnectorDefinitionResponse.model_validate(c).model_dump()
        data["usage_count"] = usage_by_connector.get(c.connector_id, 0)
        response_connectors.append(ConnectorDefinitionResponse(**data))

    return ConnectorDefinitionListResponse(
        connectors=response_connectors,
        total=total,
        page=page,
        page_size=page_size,
    )


@router.get("/{connector_id}", response_model=ConnectorDefinitionResponse)
async def get_connector_definition(
    connector_id: UUID,
    db: Session = Depends(get_db),
    current_user: CurrentUser = Depends(get_current_user),
):
    """
    Get detailed connector definition including configuration schema.
    
    Returns complete connector metadata, capabilities, and configuration requirements.
    """
    stmt = select(ConnectorDefinition).where(ConnectorDefinition.connector_id == connector_id)
    connector = db.execute(stmt).scalar_one_or_none()
    
    if not connector:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Connector definition {connector_id} not found",
        )
    
    return connector


@router.get("/{connector_id}/usage")
async def get_connector_usage(
    connector_id: UUID,
    db: Session = Depends(get_db),
    current_user: CurrentUser = Depends(get_current_user),
):
    """
    Get list of sources and destinations using this connector.
    """
    stmt = select(ConnectorDefinition).where(ConnectorDefinition.connector_id == connector_id)
    connector = db.execute(stmt).scalar_one_or_none()

    if not connector:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Connector definition {connector_id} not found",
        )

    usage = []

    # Get sources
    sources = db.query(Source).filter(
        Source.connector_definition_id == connector_id,
        Source.is_deleted == False,
        in_reach(Source, current_user),
    ).all()
    for s in sources:
        usage.append({
            "id": str(s.source_id),
            "name": s.source_name,
            "type": "source",
            "status": s.status or "draft",
        })

    # Get destinations
    destinations = db.query(Destination).filter(
        Destination.connector_definition_id == connector_id,
        Destination.is_deleted == False,
        in_reach(Destination, current_user),
    ).all()
    for d in destinations:
        usage.append({
            "id": str(d.destination_id),
            "name": d.destination_name,
            "type": "destination",
            "status": d.status or "draft",
        })

    return usage
