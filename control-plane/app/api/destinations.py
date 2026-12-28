"""Destinations API endpoints"""

from datetime import datetime, timezone
from typing import Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status, Query
from sqlalchemy.orm import Session, joinedload

from app.utils import stored_secrets
from app.utils.soft_delete import released_name
from app.utils.config_merge import drop_blank_secrets, merge_security_config
from app.database import get_db
from app.auth.dependencies import get_current_user, require_permission
from app.auth.scope import beside, in_reach
from app.models.auth import User
from app.models.source_destination import Destination
from app.models.connector import ConnectorDefinition
from app.models.connection import Connection
from app.services.audit_log import record_audit
from app import connectors
from app.config import settings
from app.services.platform import connect_settings, connect_tables, moved_login, residency_gate, rights_gate
from app.services.supported_connectors import QUERY_HISTORY, require_supported
from app.schemas.destination import (
    DestinationCreate,
    DestinationUpdate,
    DestinationResponse,
    DestinationListResponse,
)

router = APIRouter()


# ===========================
# Helper Functions
# ===========================

def _encrypt_password(password: str) -> str:
    """Encrypt password using Fernet symmetric encryption."""
    from app.utils.crypto import encrypt_secret
    return encrypt_secret(password)


def _password_apart(config: Optional[dict], request: dict) -> dict:
    """The settings without a password among them. One that was put there is the password of the request."""
    rest = {k: v for k, v in (config or {}).items() if k not in ("password", "password_encrypted")}
    if (config or {}).get("password") and not request.get("password"):
        request["password"] = config["password"]
    return rest


def _refuse_tunnel(ssh: Optional[dict]) -> None:
    if (ssh or {}).get("tunnel_host"):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="A destination cannot be reached through an SSH tunnel: no writer uses one. "
                            "Make the database reachable directly and leave the tunnel out.")


def _get_destination_by_id(
    db: Session,
    destination_id: UUID,
    user: User,
) -> Destination:
    """Get destination by ID with tenant filtering"""
    destination = (
        db.query(Destination)
        .options(joinedload(Destination.connector_definition))
        .filter(
            Destination.destination_id == destination_id,
            in_reach(Destination, user),
            Destination.is_deleted == False,
        )
        .first()
    )
    
    if not destination:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Destination {destination_id} not found",
        )
    
    return destination


# ===========================
# CRUD Endpoints
# ===========================

@router.post("", status_code=status.HTTP_201_CREATED, response_model=DestinationResponse)
async def create_destination(
    destination_data: DestinationCreate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("destinations:create")),
):
    """
    Create a new destination configuration
    
    Requires: destinations:create permission
    """
    # Validate connector definition exists and is destination type
    connector = db.query(ConnectorDefinition).filter(
        ConnectorDefinition.connector_id == destination_data.connector_definition_id,
        ConnectorDefinition.category == "destination",
    ).first()
    
    if not connector:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Destination connector {destination_data.connector_definition_id} not found",
        )
    require_supported(connector, also=QUERY_HISTORY)
    # A type that can do both is created here only as a login for query history.
    if connectors.find("destination", connector.connector_type) and connector.connector_type not in QUERY_HISTORY:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Create this destination with POST /api/v1/connect/destinations")
    
    # Check for duplicate name in tenant
    existing = db.query(Destination).filter(
        Destination.destination_name == destination_data.destination_name,
        beside(Destination, current_user.bank_id, current_user.sub_tenant_id),
        Destination.is_deleted == False,
    ).first()
    
    if existing:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Destination with name '{destination_data.destination_name}' already exists",
        )
    
    given = {"password": destination_data.password}
    config = _password_apart(destination_data.config, given)
    _refuse_tunnel(destination_data.ssh_config)
    _refuse_tunnel(config.pop("ssh_config", None))
    encrypted_password = _encrypt_password(given["password"]) if given["password"] else None
    
    # Build connection_config JSONB from individual fields + extra config
    # Merge connector-specific config
    # directly into connection_config so they are readable without nesting.
    connection_config: dict = {}
    connection_config.update(config)

    # Standard connection fields (override any config keys with the same name)
    if destination_data.host is not None:
        connection_config["host"] = destination_data.host
    if destination_data.port is not None:
        connection_config["port"] = destination_data.port
    if destination_data.database_name is not None:
        connection_config["database_name"] = destination_data.database_name
    if destination_data.schema_name is not None:
        connection_config["schema_name"] = destination_data.schema_name
    if destination_data.username is not None:
        connection_config["username"] = destination_data.username
    if encrypted_password:
        connection_config["password_encrypted"] = encrypted_password
    if destination_data.ssl_enabled:
        connection_config["ssl_enabled"] = destination_data.ssl_enabled
    if destination_data.ssl_config:
        connection_config["ssl_config"] = destination_data.ssl_config
    
    # The older writer cannot read what the Rust and connect workers send.
    if connector.connector_type in ("postgres", "postgresql") and settings.CAPTURE_FIRST_LOAD:
        connection_config.setdefault("snapshot_mode", "transform_worker")

    # Create destination
    destination = Destination(
        destination_name=destination_data.destination_name,
        connector_definition_id=destination_data.connector_definition_id,
        connector_version=destination_data.connector_version,
        connection_config=connection_config,
        status=destination_data.status or "draft",
        sub_tenant_id=current_user.sub_tenant_id,
        bank_id=current_user.bank_id,
    )
    
    db.add(destination)
    db.commit()
    db.refresh(destination)

    record_audit(
        db,
        "destination.create",
        user=current_user,
        resource_type="destination",
        resource_id=str(destination.destination_id),
        details={"destination_name": destination.destination_name, "connector_type": connector.connector_type},
    )

    # Load connector definition for response
    db.refresh(destination, ["connector_definition"])
    
    # Build response - convert connector_definition ORM to dict
    dest_dict = {
        "destination_id": destination.destination_id,
        "destination_name": destination.destination_name,
        "connector_definition_id": destination.connector_definition_id,
        "connector_version": destination.connector_version,
        "status": destination.status,
        "host": destination.host,
        "port": destination.port,
        "database_name": destination.database_name,
        "schema_name": destination.schema_name,
        "username": destination.username,
        "password": "********",
        "ssl_enabled": destination.ssl_enabled,
        "connection_test_status": destination.connection_test_status,
        "connection_test_error": destination.connection_test_error,
        "connection_test_at": destination.connection_test_at,
        "sub_tenant_id": destination.sub_tenant_id,
        "bank_id": destination.bank_id,
        "created_at": destination.created_at,
        "updated_at": destination.updated_at,
        "is_deleted": destination.is_deleted,
        "deleted_at": destination.deleted_at,
        "connector_definition": {
            "connector_id": str(connector.connector_id),
            "connector_name": connector.connector_name,
            "connector_type": connector.connector_type,
            "category": connector.category,
        } if connector else None,
    }
    response_data = DestinationResponse(**dest_dict)
    
    return response_data


@router.get("", response_model=DestinationListResponse)
async def list_destinations(
    status_filter: Optional[str] = Query(None, alias="status"),
    connector_type: Optional[str] = Query(None),
    connector_definition_id: Optional[UUID] = Query(None),
    search: Optional[str] = Query(None),
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=100),
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """
    List all destinations for the current tenant
    
    Supports filtering by:
    - status: draft, active, inactive
    - connector_type: MySQL Destination, PostgreSQL Destination, etc.
    - connector_definition_id: specific connector
    - search: search in destination name
    
    Results are paginated.
    """
    # Build base query with tenant filtering
    query = (
        db.query(Destination)
        .options(joinedload(Destination.connector_definition))
        .filter(
            in_reach(Destination, current_user),
            Destination.is_deleted == False,
        )
    )
    
    # Apply filters
    if status_filter:
        query = query.filter(Destination.status == status_filter)
    
    if connector_definition_id:
        query = query.filter(Destination.connector_definition_id == connector_definition_id)
    
    if connector_type:
        query = query.join(ConnectorDefinition).filter(
            ConnectorDefinition.connector_name.ilike(f"%{connector_type}%")
        )
    
    if search:
        query = query.filter(
            Destination.destination_name.ilike(f"%{search}%")
        )
    
    # Get total count
    total = query.count()
    
    # Apply pagination
    offset = (page - 1) * page_size
    destinations = query.order_by(Destination.created_at.desc()).offset(offset).limit(page_size).all()
    
    # Mask passwords
    destination_responses = []
    for dest in destinations:
        dest_response = DestinationResponse.model_validate(dest)
        dest_response.password = "********"
        destination_responses.append(dest_response)
    
    total_pages = (total + page_size - 1) // page_size
    
    return DestinationListResponse(
        destinations=destination_responses,
        total=total,
        page=page,
        page_size=page_size,
        total_pages=total_pages,
    )


@router.get("/{destination_id}", response_model=DestinationResponse)
async def get_destination(
    destination_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """Get destination details by ID"""
    destination = _get_destination_by_id(db, destination_id, current_user)
    
    # Mask password
    response_data = DestinationResponse.model_validate(destination)
    response_data.password = "********"
    
    return response_data


@router.patch("/{destination_id}", response_model=DestinationResponse)
async def update_destination(
    destination_id: UUID,
    destination_data: DestinationUpdate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("destinations:update")),
):
    """
    Update destination configuration
    
    Requires: destinations:update permission
    """
    destination = _get_destination_by_id(db, destination_id, current_user)
    
    if (connect_settings.of(destination.connection_config) is not None
            and set(destination_data.model_dump(exclude_unset=True)) - {"destination_name", "status"}):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Change these settings with PATCH /api/v1/connect/destinations")

    # Check for duplicate name if name is being changed
    if destination_data.destination_name and destination_data.destination_name != destination.destination_name:
        existing = db.query(Destination).filter(
            beside(Destination, destination.bank_id, destination.sub_tenant_id),
            Destination.destination_name == destination_data.destination_name,
            Destination.is_deleted == False,
            Destination.destination_id != destination_id,
        ).first()
        
        if existing:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail=f"Destination with name '{destination_data.destination_name}' already exists",
            )
    
    # Update fields
    update_data = destination_data.model_dump(exclude_unset=True)
    
    before, was_at = dict(destination.connection_config or {}), connect_tables.whereabouts(destination)
    config = _password_apart(update_data.get("config"), update_data)
    repeated = config.pop("ssh_config", None)  # a form may send back what it was shown
    if (repeated or {}).get("tunnel_host") != (before.get("ssh_config") or {}).get("tunnel_host"):
        _refuse_tunnel(repeated)
    entered = {**config, "password": update_data.pop("password", None)}
    if moved_login.given(entered["password"]):
        destination.connection_config = {**before, "password_encrypted": _encrypt_password(entered["password"])}

    # Handle connector-specific config — merge into connection_config directly
    if "config" in update_data:
        update_data.pop("config")
        current_cfg = dict(destination.connection_config or {})
        new_config = stored_secrets.keep_hidden(current_cfg, drop_blank_secrets(config))
        current_cfg.update(new_config)
        destination.connection_config = current_cfg

    # No writer uses a tunnel to a destination. One that is stored from before can only be taken away.
    if "ssh_config" in update_data:
        _refuse_tunnel(update_data.pop("ssh_config"))
        destination.connection_config = {k: v for k, v in (destination.connection_config or {}).items() if k != "ssh_config"}
    if "ssl_config" in update_data:
        update_data["ssl_config"] = merge_security_config(
            (destination.connection_config or {}).get("ssl_config"), update_data["ssl_config"]
        )

    # Handle standard connection fields that live inside connection_config
    conn_fields = {"host", "port", "database_name", "schema_name", "username",
                   "ssl_enabled", "ssl_config", "bucket_name", "region",
                   "path_prefix", "output_format", "compression"}
    conn_updates = {k: v for k, v in update_data.items() if k in conn_fields}
    if conn_updates:
        current_cfg = dict(destination.connection_config or {})
        current_cfg.update(conn_updates)
        destination.connection_config = current_cfg
        update_data = {k: v for k, v in update_data.items() if k not in conn_fields}

    moved_login.require_for_destination(before, destination.connection_config or {}, entered)

    # Apply remaining top-level ORM fields (destination_name, connector_version, status)
    for field, value in update_data.items():
        if hasattr(destination, field):
            setattr(destination, field, value)
    
    rights_gate.require_system(db, destination)
    residency_gate.require_destination(db, destination)
    connect_tables.refuse_moved(db, destination, current_user, was_at)
    db.commit()
    db.refresh(destination)

    record_audit(
        db,
        "destination.update",
        user=current_user,
        resource_type="destination",
        resource_id=str(destination.destination_id),
        details={"fields": list(update_data.keys())},
    )

    # Mask password
    response_data = DestinationResponse.model_validate(destination)
    response_data.password = "********"

    return response_data


@router.delete("/{destination_id}", status_code=status.HTTP_204_NO_CONTENT)
async def delete_destination(
    destination_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("destinations:delete")),
):
    """
    Delete destination (soft delete)
    
    Requires: destinations:delete permission
    
    Will fail if there are active connections using this destination.
    """
    destination = _get_destination_by_id(db, destination_id, current_user)
    
    # Check for active connections
    active_connections = db.query(Connection).filter(
        Connection.destination_id == destination_id,
        Connection.status.in_(["active", "running"]),
        Connection.is_deleted == False,
    ).count()
    
    if active_connections > 0:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Cannot delete destination with {active_connections} active connections",
        )
    
    # Soft delete
    destination.is_deleted = True
    destination.destination_name = released_name(destination.destination_name, destination.destination_id)
    destination.deleted_at = datetime.now(timezone.utc)
    
    db.commit()
