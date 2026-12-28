"""Connections API endpoints"""

import os
from datetime import datetime
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status, Query
from sqlalchemy import func, case, select
from sqlalchemy.orm import Session, joinedload, noload

from app.utils.soft_delete import released_name
from app.database import get_db
from app.auth.dependencies import get_current_user, require_permission
from app.auth.scope import beside, in_reach, may_open
from app.models.auth import User
from app.models.connection import Connection, Stream
from app.models.source_destination import Source, Destination
from app.models.monitoring import InitialLoadCheckpoint
from app.services.audit_log import record_audit
from app.services.platform import (
    capture_columns, capture_loads, capture_modes, capture_slots, capture_table_checks, capture_tunnel, connect_settings, connect_tables,
    privacy_sealed, residency_gate, rights_gate, transform_checks,
)
from app.services.platform.capture_loads import dest_needs_transform_worker as _dest_needs_transform_worker
from app.services.supported_connectors import require_supported
from app import connectors
from app.connectors.steps import refused as refused_steps, refused_by_postgres, refused_expressions
from app.config import settings
from app.schemas.connection import (
    ConnectionCreate,
    ConnectionUpdate,
    ConnectionResponse,
    ConnectionListResponse,
    ConnectionActivateRequest,
    ConnectionActivateResponse,
    SyncTriggerResponse,
    ConnectionStats,
    StreamCreate,
    StreamUpdate,
    StreamResponse,
)

router = APIRouter()


# v1.3.9: CDC batching config (Redis Streams migration — see
# transform-worker/cdc_stream_consumer.py). A connection's CDC events can be
# applied to the destination one at a time ("per_event", the old behavior)
# or accumulated by the transform-worker's consumer-side read-loop into a
# single upsert-commit + single delete-commit per batch ("per_batch") —
# whichever of max_events/max_wait_minutes is hit first. Deliberately ONE
# combined threshold (not separate insert/update/delete thresholds): after
# PK-based compaction every batch only ever has 2 real buckets (upsert,
# delete), since INSERT/UPDATE both collapse to "upsert" for Iceberg.
DEFAULT_CDC_BATCH_MAX_EVENTS = int(os.environ.get("DEFAULT_CDC_BATCH_MAX_EVENTS", "500"))
DEFAULT_CDC_BATCH_MAX_WAIT_MINUTES = float(os.environ.get("DEFAULT_CDC_BATCH_MAX_WAIT_MINUTES", "1"))


def _resolve_cdc_batch_config(resource_limits: dict) -> dict:
    """Resolve ``resource_limits.cdc_batch_mode``/``cdc_batch_max_events``/
    ``cdc_batch_max_wait_minutes`` into the effective config the
    transform-worker's CDC stream consumer applies for this connection.
    ``"per_event"`` (unset default — matches the pre-v1.3.9 behavior) means
    no batching at all; ``"per_batch"`` accumulates via a read-loop up to
    ``max_events`` OR ``max_wait_minutes``, whichever comes first.
    """
    rl = resource_limits or {}
    mode = str(rl.get("cdc_batch_mode") or "per_event").lower()
    if mode not in ("per_event", "per_batch"):
        mode = "per_event"
    try:
        max_events = int(rl.get("cdc_batch_max_events") or DEFAULT_CDC_BATCH_MAX_EVENTS)
    except (TypeError, ValueError):
        max_events = DEFAULT_CDC_BATCH_MAX_EVENTS
    try:
        max_wait_minutes = float(rl.get("cdc_batch_max_wait_minutes") or DEFAULT_CDC_BATCH_MAX_WAIT_MINUTES)
    except (TypeError, ValueError):
        max_wait_minutes = DEFAULT_CDC_BATCH_MAX_WAIT_MINUTES
    return {
        "mode": mode,
        "max_events": max(1, max_events),
        "max_wait_minutes": max(0.05, max_wait_minutes),
    }

# ===========================
# Helper Functions
# ===========================

def _get_connection_by_id(
    db: Session,
    connection_id: UUID,
    user: User,
    include_relations: bool = True,
    include_streams: bool = True,
) -> Connection:
    """Get connection by ID with tenant filtering.

    ``include_streams`` is separate from ``include_relations`` because a
    connection can have thousands of Stream rows (each with its own
    column_mapping/transform_overrides JSONB blob) -- joinedload-ing them
    for every plain "get this connection" call (e.g. the connection detail
    page's primary fetch) is exactly the unbounded-payload problem already
    fixed for streams.py's list endpoint. Callers that only need
    source/destination should pass include_streams=False and use the
    dedicated paginated stream endpoints for stream data.
    """
    query = db.query(Connection).filter(
        Connection.connection_id == connection_id,
        in_reach(Connection, user),
        Connection.is_deleted == False,
    )

    if include_relations:
        query = query.options(
            joinedload(Connection.source).joinedload(Source.connector_definition),
            joinedload(Connection.destination).joinedload(Destination.connector_definition),
        )
        if include_streams:
            query = query.options(joinedload(Connection.streams))
        else:
            # noload (not just "don't joinedload"): stops pydantic's later
            # ConnectionResponse.model_validate(connection) from triggering
            # a LAZY select-all-streams the moment it does getattr(conn,
            # "streams") -- without this, skipping the joinedload above
            # only avoids the JOIN row-multiplication, the N-row SELECT
            # still fires and still costs a full table scan for a
            # thousands-of-streams connection just to immediately discard it.
            query = query.options(noload(Connection.streams))

    connection = query.first()
    
    if not connection:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Connection {connection_id} not found",
        )
    
    return connection


def _validate_connection_compatibility(
    db: Session,
    source: Source,
    destination: Destination,
) -> tuple[bool, str, List[str]]:
    """
    Validate if source and destination are compatible
    Returns: (is_valid, message, issues_list)
    """
    issues = []
    
    # Check if source and destination exist and are active
    if source.status not in ["active", "draft"]:
        issues.append(f"Source '{source.source_name}' is not active (status: {source.status})")
    
    if destination.status not in ["active", "draft"]:
        issues.append(f"Destination '{destination.destination_name}' is not active (status: {destination.status})")
    
    capabilities = source.connector_definition.capabilities or {}
    if not capabilities.get("supports_cdc", False):
        issues.append(f"Source connector '{source.connector_definition.connector_name}' does not support CDC")

    # Validate connection test results
    if source.connection_test_status in ("failure", "failed"):
        issues.append(f"Source connection test failed: {source.connection_test_error}")
    
    if destination.connection_test_status in ("failure", "failed"):
        issues.append(f"Destination connection test failed: {destination.connection_test_error}")
    
    is_valid = len(issues) == 0
    message = "Connection is valid and compatible" if is_valid else "Connection validation failed"
    
    return is_valid, message, issues


def _refuse_history_login(destination: Destination) -> None:
    """A login that was saved to read query history has no settings for writing: nothing would ever be copied."""
    kind = destination.connector_definition
    if connectors.find("destination", kind.connector_type) and connect_settings.of(destination.connection_config) is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=(
            f"'{destination.destination_name}' was set up only to read query history. "
            f"Add {kind.connector_name} as a destination and choose that one."))


def _refuse_lost_steps(destination: Optional[Destination], steps: Optional[Dict[str, Any]], keys: Any = ()) -> None:
    """The writer of the destination must be able to run every step. A mask must not be accepted and then never applied."""
    kind = destination.connector_definition if destination is not None else None
    if kind is None:
        return
    given = (steps or {}).get("transforms")
    if connectors.find("destination", kind.connector_type):
        reason = refused_steps(given, keys or ())
    else:
        reason = (refused_by_postgres if (kind.connector_type or "").lower() in ("postgres", "postgresql") else refused_expressions)(given)
    if reason:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=reason)


def _refuse_unreadable(source: Source) -> None:
    if reason := capture_tunnel.why_not(source.connector_definition.connector_type, source.ssh_config, source.ssl_enabled, source.ssl_config, source.config):
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"The source cannot be read. {reason}")


def _refuse_inline_postgres(source: Source, destination: Destination) -> None:
    """Sources of the connect service send to the transform-worker only; the older writer never sees them."""
    if (connectors.find("source", source.connector_definition.connector_type)
            and not _dest_needs_transform_worker(destination.connector_definition.connector_type,
                                                 (destination.connection_config or {}).get("snapshot_mode"))):
        raise HTTPException(status.HTTP_409_CONFLICT, detail=(
            f"'{destination.destination_name}' uses the older way of writing to PostgreSQL, which cannot take "
            f"{source.connector_definition.connector_name}. Open the destination and move it to the present writer first."))


async def _start_streaming(connection: Connection) -> None:
    """Tell the CDC worker to stream this connection. The worker that loads its tables asks for it, too.

    Safe to call again for a connection that already streams. A failure is logged and does
    not abort the request: the workers also look for active connections on their own.
    """
    import os
    import json as _json
    import logging as _logging
    import httpx

    from app.config import settings

    log = _logging.getLogger(__name__)
    connection_id = str(connection.connection_id)

    # Resource admission control: this connection is now ACTIVE, so it holds a standing CDC baseline reservation in the
    # ledger for its entire lifetime (released only on delete — see
    # delete_connection's teardown_committer block below). Idempotent
    # (HSETNX-based) so resume / trigger-sync re-calling this function
    # doesn't double-reserve. Never blocks activation on a ledger/Redis
    # failure — best-effort, matching this function's existing
    # "log and continue" contract for Redis/HTTP calls below.
    try:
        from app.services import resource_ledger as _resource_ledger
        _resource_ledger.ensure_baseline_reservation(connection_id)
    except Exception as exc:
        log.warning("resource_ledger: baseline reservation failed for connection=%s: %s", connection_id, exc)

    # Notify the worker via Redis pub/sub AND HTTP
    worker_url = os.environ.get("WORKER_CONTROL_URL", getattr(settings, "WORKER_CONTROL_URL", ""))
    worker_token = os.environ.get("WORKER_SHARED_SECRET", getattr(settings, "WORKER_SHARED_SECRET", ""))

    # Build a rich command payload with source and connection context
    command_payload = _json.dumps({
        "action": "start-streaming",
        "connection_id": connection_id,
        "source_id": str(connection.source_id),
        "destination_id": str(connection.destination_id),
    })

    # Publish to Redis so the cdc-worker command listener picks it up
    try:
        import redis
        # settings.REDIS_URL (not the raw env var) already has
        # REDIS_PASSWORD injected by its model_validator when the
        # password arrives as a separate env var — reading os.environ
        # first bypassed that and silently broke auth.
        redis_url = getattr(settings, "REDIS_URL", "redis://localhost:6379")
        r = redis.from_url(redis_url)
        r.publish("fusion:commands", command_payload)
        log.info("Published start-streaming command to Redis for connection=%s", connection_id)
    except Exception as exc:
        log.warning("Could not publish to Redis (connection=%s): %s", connection_id, exc)

    # Also attempt HTTP POST directly to the worker
    if not worker_url:
        # Default to the docker service name in dev
        worker_url = os.environ.get("CDC_WORKER_URL", "http://localhost:8081")

    try:
        resp = httpx.post(
            f"{worker_url}/internal/start-streaming",
            json={"connection_id": connection_id},
            headers={"X-Worker-Token": worker_token},
            timeout=5.0,
        )
        log.info("Notified worker to start streaming connection=%s HTTP %s", connection_id, resp.status_code)
    except Exception as exc:
        log.warning("Could not notify worker via HTTP (connection=%s): %s", connection_id, exc)


def _check_worker_reachable(db: Optional[Session] = None) -> bool:
    """Determine whether at least one CDC worker is alive.

    The CDC workers run in separate pods and their HTTP /health endpoint is
    not exposed via a Service — the control plane cannot reach them via
    ``localhost:8081`` in a Kubernetes deployment.  The authoritative liveness
    signal is the ``worker_heartbeats`` table, which workers upsert every
    ``HEARTBEAT_INTERVAL`` seconds (default 30s).

    This function returns True if any worker has heartbeated within the last
    90 seconds.  If a ``db`` session is not supplied, the HTTP probe is used
    as a best-effort fallback (useful in unit tests / standalone scripts).
    """
    import os
    from datetime import datetime, timedelta

    if db is not None:
        try:
            from app.models.monitoring import WorkerHeartbeat
            cutoff = datetime.utcnow() - timedelta(seconds=90)
            recent = (
                db.query(WorkerHeartbeat)
                .filter(WorkerHeartbeat.last_heartbeat_at >= cutoff)
                .filter(WorkerHeartbeat.status.in_(["running", "idle", "healthy"]))
                .first()
            )
            if recent is not None:
                return True
        except Exception:
            pass

    # Fallback: HTTP probe (works when control-plane and worker share a pod
    # or when CDC_WORKER_URL is explicitly set to the worker Service).
    import httpx
    from app.config import settings
    worker_url = os.environ.get("CDC_WORKER_URL", os.environ.get("WORKER_CONTROL_URL", "http://localhost:8081"))
    try:
        resp = httpx.get(f"{worker_url}/health", timeout=6.0)
        return resp.status_code < 500
    except Exception:
        return False


def _delete_redis_cdc_keys(source_id: str) -> None:
    """
    Delete all Redis CDC stream keys belonging to a given source_id.
    Key format: cdc:{bank_id}:{tenant_id}:{source_id}:{schema}:{table}
    Scans for 'cdc:*:{source_id}:*' and deletes them all.
    """
    import os, logging as _logging
    from app.config import settings
    log = _logging.getLogger(__name__)
    try:
        import redis
        redis_url = getattr(settings, "REDIS_URL", "redis://localhost:6379")
        r = redis.from_url(redis_url)
        cursor = 0
        deleted = 0
        while True:
            cursor, keys = r.scan(cursor, match=f"cdc:*:{source_id}:*", count=100)
            if keys:
                r.delete(*keys)
                deleted += len(keys)
            if cursor == 0:
                break
        if deleted:
            log.info("Deleted %d Redis CDC stream key(s) for source_id=%s", deleted, source_id)
    except Exception as exc:
        log.warning("Could not clean Redis CDC keys for source_id=%s: %s", source_id, exc)


def _stop_worker_streaming(connection: Connection) -> None:
    """
    Publish a stop-streaming command to the cdc-worker via Redis pub/sub.
    Used when pausing or deleting a connection.
    """
    import os
    import json as _json
    import logging as _logging

    from app.config import settings

    log = _logging.getLogger(__name__)
    connection_id = str(connection.connection_id)

    try:
        import redis
        redis_url = getattr(settings, "REDIS_URL", "redis://localhost:6379")
        r = redis.from_url(redis_url)
        r.publish("fusion:commands", _json.dumps({
            "action": "stop-streaming",
            "connection_id": connection_id,
            "source_id": str(connection.source_id),
        }))
        log.info("Published stop-streaming command to Redis for connection=%s", connection_id)
    except Exception as exc:
        log.warning("Could not publish stop-streaming to Redis (connection=%s): %s", connection_id, exc)


# ===========================
# CRUD Endpoints
# ===========================

@router.post("", status_code=status.HTTP_201_CREATED, response_model=ConnectionResponse)
async def create_connection(
    connection_data: ConnectionCreate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:create")),
):
    """
    Create a new connection between source and destination
    
    Requires: connections:create permission
    """
    # Validate source exists and is accessible
    source = db.query(Source).filter(
        Source.source_id == connection_data.source_id, in_reach(Source, current_user), Source.is_deleted == False).first()

    if not source:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Source {connection_data.source_id} not found",
        )

    # Validate destination exists and is accessible
    destination = db.query(Destination).filter(
        Destination.destination_id == connection_data.destination_id, in_reach(Destination, current_user), Destination.is_deleted == False).first()

    if not destination:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Destination {connection_data.destination_id} not found",
        )
    require_supported(destination.connector_definition)
    _refuse_history_login(destination)
    _refuse_inline_postgres(source, destination)
    _refuse_unreadable(source)
    source_type = source.connector_definition.connector_type
    if (connectors.find("destination", destination.connector_definition.connector_type)
            and not connectors.find("source", source_type) and not settings.capture_loads_type(source_type)):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=f"{destination.connector_definition.connector_name} needs the capture worker to load {source_type} "
                   f"sources. Add {source_type} to CAPTURE_FIRST_LOAD first.",
        )
    
    # Validate compatibility
    is_valid, message, issues = _validate_connection_compatibility(
        db, source, destination
    )
    
    if not is_valid and connection_data.status == "active":
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Cannot create active connection: {'; '.join(issues)}",
        )
    
    # A connection belongs to whom its source belongs, also when a superuser makes it.
    owner = source if source.bank_id is not None else current_user

    # Check for duplicate name
    existing = db.query(Connection).filter(
        beside(Connection, owner.bank_id, owner.sub_tenant_id),
        Connection.connection_name == connection_data.connection_name,
        Connection.is_deleted == False,
    ).first()
    
    if existing:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Connection with name '{connection_data.connection_name}' already exists",
        )
    
    # Create connection
    connection = Connection(
        connection_name=connection_data.connection_name,
        source_id=connection_data.source_id,
        destination_id=connection_data.destination_id,
        sync_mode="cdc",
        sync_type="CDC",
        resource_limits=connection_data.resource_limits,
        status=connection_data.status,
        sub_tenant_id=owner.sub_tenant_id,
        bank_id=owner.bank_id,
    )
    
    db.add(connection)
    db.flush()  # Get connection ID for streams
    
    # Resolve default destination schema once — used as fallback for any stream
    # that doesn't explicitly specify destination_schema_name.
    dest_obj = db.query(Destination).filter(Destination.destination_id == connection_data.destination_id).first()
    dest_cfg = (dest_obj.connection_config if dest_obj and isinstance(dest_obj.connection_config, dict) else {})
    default_dest_schema = (dest_obj.schema_name if dest_obj else None) or dest_cfg.get("namespace") or "public"

    # Create streams if provided
    if connection_data.streams:
        for stream_data in connection_data.streams:
            _refuse_lost_steps(dest_obj, stream_data.transform_steps, stream_data.primary_keys)
            stream = Stream(
                connection_id=connection.connection_id,
                stream_name=stream_data.stream_name,
                stream_namespace=stream_data.stream_namespace,
                source_table_name=stream_data.source_table_name or stream_data.stream_name,
                source_schema_name=stream_data.source_schema_name or stream_data.stream_namespace or "",
                destination_table_name=stream_data.destination_table_name or stream_data.source_table_name or stream_data.stream_name,
                # Auto-fill destination schema from destination config when not provided in request
                destination_schema_name=stream_data.destination_schema_name or default_dest_schema,
                sync_mode="cdc",
                primary_keys=stream_data.primary_keys or [],
                cursor_field=stream_data.cursor_field,
                is_enabled=stream_data.is_enabled if stream_data.is_enabled is not None else True,
                transform_overrides=stream_data.transform_steps or {},
            )
            db.add(stream)
            capture_columns.choose(db, connection, source, destination, stream,
                                   stream_data.model_dump(include={"selected_columns", "column_mapping"}), current_user.user_id)
    
    rights_gate.require(db, connection)
    residency_gate.require(db, connection)
    privacy_sealed.require(db, connection)
    connect_tables.refuse_shared(db, connection, current_user)
    if connection.status == "active":
        capture_loads.require_loader(db, connection)
    db.commit()
    db.refresh(connection)

    record_audit(
        db,
        "connection.create",
        user=current_user,
        resource_type="connection",
        resource_id=str(connection.connection_id),
        details={"connection_name": connection.connection_name, "sync_mode": connection.sync_mode},
    )

    # Trigger initial sync automatically if connection is created as active
    if connection.status == "active":
        connection.initial_load_started_at = datetime.utcnow()
        await _start_streaming(connection)
        db.commit()
    
    # Deliberately re-fetch via _get_connection_by_id(include_streams=False)
    # instead of db.refresh(): a source with thousands of tables means
    # thousands of Stream rows, each carrying its own
    # column_mapping/transform_overrides JSONB blob, and loading +
    # re-serializing all of them into this response is exactly the
    # unbounded-payload problem already found and fixed for streams.py's
    # list_streams and /stats's stream count (this was the concrete
    # "connection-create POST dies on a large source" complaint). The
    # noload() this helper applies stops pydantic's model_validate from
    # even lazy-triggering the full select. Use
    # GET /streams/connections/{id}/streams (paginated) for stream detail.
    connection = _get_connection_by_id(db, connection.connection_id, current_user, include_streams=False)

    response = ConnectionResponse.model_validate(connection)
    response.streams = None
    return response


@router.get("", response_model=ConnectionListResponse)
async def list_connections(
    status_filter: Optional[str] = Query(None, alias="status"),
    sync_mode: Optional[str] = Query(None),
    source_id: Optional[UUID] = Query(None),
    destination_id: Optional[UUID] = Query(None),
    search: Optional[str] = Query(None),
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=100),
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """
    List all connections for the current tenant
    
    Supports filtering by:
    - status: draft, active, paused, inactive
    - sync_mode: cdc, full_refresh, incremental
    - source_id: specific source
    - destination_id: specific destination
    - search: search in connection name
    
    Results are paginated.
    """
    # Build base query with tenant filtering
    query = (
        db.query(Connection)
        .options(
            joinedload(Connection.source).joinedload(Source.connector_definition),
            joinedload(Connection.destination).joinedload(Destination.connector_definition),
        )
        .filter(
            in_reach(Connection, current_user),
            Connection.is_deleted == False,
        )
    )
    
    # Apply filters
    if status_filter:
        query = query.filter(Connection.status == status_filter)
    
    if sync_mode:
        query = query.filter(Connection.sync_mode == sync_mode)
    
    if source_id:
        query = query.filter(Connection.source_id == source_id)
    
    if destination_id:
        query = query.filter(Connection.destination_id == destination_id)
    
    if search:
        query = query.filter(Connection.connection_name.ilike(f"%{search}%"))
    
    # Get total count
    total = query.count()
    
    # Apply pagination
    offset = (page - 1) * page_size
    connections = query.order_by(Connection.created_at.desc()).offset(offset).limit(page_size).all()
    
    # Convert to response models
    connection_responses = [ConnectionResponse.model_validate(conn) for conn in connections]
    
    total_pages = (total + page_size - 1) // page_size
    
    return ConnectionListResponse(
        connections=connection_responses,
        total=total,
        page=page,
        page_size=page_size,
        total_pages=total_pages,
    )


@router.get("/{connection_id}", response_model=ConnectionResponse)
async def get_connection(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """Get connection details by ID"""
    connection = _get_connection_by_id(db, connection_id, current_user, include_streams=False)
    response = ConnectionResponse.model_validate(connection)
    response.streams = None
    return response


@router.patch("/{connection_id}", response_model=ConnectionResponse)
async def update_connection(
    connection_id: UUID,
    connection_data: ConnectionUpdate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Update connection configuration
    
    Requires: connections:update permission
    """
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    
    # Check for duplicate name if name is being changed
    if connection_data.connection_name and connection_data.connection_name != connection.connection_name:
        existing = db.query(Connection).filter(
            beside(Connection, connection.bank_id, connection.sub_tenant_id),
            Connection.connection_name == connection_data.connection_name,
            Connection.is_deleted == False,
            Connection.connection_id != connection_id,
        ).first()
        
        if existing:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail=f"Connection with name '{connection_data.connection_name}' already exists",
            )
    
    # Prevent status change to active if connection is running
    if connection_data.status and connection.status == "active" and connection_data.status != "active":
        # TODO: Check if sync is currently running
        pass
    
    # Update fields
    update_dict = connection_data.model_dump(exclude_unset=True)
    was_active = connection.status == "active"
    was_draft = connection.status == "draft"
    
    for field, value in update_dict.items():
        setattr(connection, field, value)
    
    if connection.status == "active":
        rights_gate.require(db, connection)
        residency_gate.require(db, connection)
        capture_columns.require_path(db, connection)
        capture_modes.require_possible(db, connection)
        if not was_active:
            privacy_sealed.require(db, connection)
            capture_table_checks.require(db, connection)
            capture_modes.before_start(db, connection, current_user.user_id)
    if was_draft:
        connect_tables.refuse_shared(db, connection, current_user)
    db.commit()
    db.refresh(connection)

    record_audit(
        db,
        "connection.update",
        user=current_user,
        resource_type="connection",
        resource_id=str(connection.connection_id),
        details={"fields": list(update_dict.keys())},
    )

    # Load relationships
    db.refresh(connection, ["source", "destination", "streams"])

    return ConnectionResponse.model_validate(connection)


@router.delete("/{connection_id}", status_code=status.HTTP_204_NO_CONTENT)
async def delete_connection(
    connection_id: UUID,
    force: bool = Query(False, description="Force delete even if active"),
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:delete")),
):
    """
    Delete connection (soft delete)
    
    Requires: connections:delete permission
    
    Will fail if connection is active unless force=true.
    """
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    
    # Check if connection is active
    if connection.status == "active" and not force:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail="Cannot delete active connection. Pause or deactivate first, or use force=true",
        )
    
    # Soft delete
    previous_status = connection.status
    connection.is_deleted = True
    connection.deleted_at = datetime.utcnow()
    connection.status = "inactive"
    connection.connection_name = released_name(connection.connection_name, connection.connection_id)

    # A draft never streamed, so there is nothing to stop or clean up. The stream keys are
    # per source: deleting them while another connection uses the source loses its events.
    if previous_status != "draft":
        others = db.execute(
            select(func.count()).select_from(Connection).where(
                Connection.source_id == connection.source_id,
                Connection.connection_id != connection.connection_id,
                Connection.is_deleted == False,  # noqa: E712
            )
        ).scalar()
        if not others:
            _delete_redis_cdc_keys(str(connection.source_id))

    # Resource admission control: release BOTH the standing CDC baseline
    # reservation and any in-flight transient initial-load reservation for
    # this connection (see app/services/resource_ledger.py). A deleted
    # connection can't be "active" or "currently syncing" anymore either
    # way, so both are released regardless of which one(s) were actually
    # held. Never blocks the delete — same best-effort contract as the
    # committer teardown below.
    try:
        from app.services import resource_ledger as _resource_ledger
        _resource_ledger.release_all(str(connection_id))
    except Exception:
        import logging as _logging
        _logging.getLogger(__name__).exception(
            "delete_connection: resource_ledger release failed for connection=%s", connection_id,
        )

    # Disable all streams for this connection, and tear down the
    # connection's single dynamically-provisioned Iceberg committer (see
    # app/services/committer_provisioner.py; older releases made one at
    # activation time). v1.4.x Phase 1:
    # one committer now exists PER CONNECTION rather than per (connection,
    # table) pair, so teardown_committer() is called once for the
    # connection (not once per stream). Never blocks the delete on a
    # teardown failure — an orphaned committer Deployment is a cleanup
    # nuisance, not a reason to fail the connection delete.
    dest_connector_type = ""
    if connection.destination and connection.destination.connector_definition:
        dest_connector_type = (connection.destination.connector_definition.connector_type or "").lower()
    for stream in db.query(Stream).filter(Stream.connection_id == connection_id).all():
        stream.is_enabled = False
    if dest_connector_type == "iceberg":
        try:
            from app.services.committer_provisioner import teardown_committer
            teardown_committer(connection_id=str(connection_id))
        except Exception:
            import logging as _logging
            _logging.getLogger(__name__).exception(
                "delete_connection: committer teardown failed for connection=%s",
                connection_id,
            )

    # Cancel any running jobs
    from app.models.monitoring import ConnectionRun
    db.query(ConnectionRun).filter(
        ConnectionRun.connection_id == connection_id,
        ConnectionRun.status.in_(["running", "pending"]),
    ).update({"status": "cancelled", "updated_at": datetime.utcnow()}, synchronize_session=False)

    if previous_status != "draft":
        # Only a delete lets go of the replication slot. A pause keeps it, or changes would be lost.
        capture_slots.connection_changed(db, connection)

    db.commit()

    # After the commit: the worker asks which sources are left as soon as it hears this.
    if previous_status != "draft":
        _stop_worker_streaming(connection)


# ===========================
# Connection Actions
# ===========================

@router.post("/{connection_id}/activate", response_model=ConnectionActivateResponse)
async def activate_connection(
    connection_id: UUID,
    activate_request: ConnectionActivateRequest = ConnectionActivateRequest(),
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Activate connection and start syncing
    
    Requires: connections:update permission
    """
    connection = _get_connection_by_id(db, connection_id, current_user)
    
    capture_modes.require_possible(db, connection)
    if connection.status == "active":
        return ConnectionActivateResponse(
            connection_id=connection_id,
            status="active",
            message="Connection is already active",
            activated_at=datetime.utcnow(),
        )
    
    # What the rules forbid is refused before anybody contacts the source.
    rights_gate.require(db, connection)
    residency_gate.require(db, connection)
    privacy_sealed.require(db, connection)
    capture_columns.require_path(db, connection)
    capture_loads.require_loader(db, connection)

    # Validate if requested
    if activate_request.validate_first:
        is_valid, _message, issues = _validate_connection_compatibility(db, connection.source, connection.destination)
        if not is_valid:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail=f"Connection validation failed: {'; '.join(issues)}",
            )
        capture_table_checks.require(db, connection)
    
    # Activate connection
    capture_modes.before_start(db, connection, current_user.user_id)
    connection.status = "active"
    connect_tables.refuse_shared(db, connection, current_user)
    
    # The first load tells the control plane when it is done.
    connection.initial_load_started_at = datetime.utcnow()
    await _start_streaming(connection)
    
    db.commit()
    
    return ConnectionActivateResponse(
        connection_id=connection_id,
        status="active",
        message="Connection activated successfully",
        activated_at=datetime.utcnow(),
    )


@router.post("/{connection_id}/pause", response_model=dict)
async def pause_connection(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Pause connection (stop streaming)
    
    Requires: connections:update permission
    """
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    
    if connection.status != "active":
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Cannot pause connection with status '{connection.status}'",
        )
    
    connection.status = "paused"
    _stop_worker_streaming(connection)
    
    db.commit()
    
    return {
        "connection_id": connection_id,
        "status": "paused",
        "message": "Connection paused successfully",
        "paused_at": datetime.utcnow(),
    }


@router.post("/{connection_id}/resume", response_model=dict)
async def resume_connection(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Resume paused connection
    
    Requires: connections:update permission
    """
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    
    if connection.status != "paused":
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Cannot resume connection with status '{connection.status}'",
        )
    
    capture_modes.require_possible(db, connection)
    rights_gate.require(db, connection)
    residency_gate.require(db, connection)
    privacy_sealed.require(db, connection)
    capture_columns.require_path(db, connection)
    capture_table_checks.require(db, connection)
    capture_loads.require_loader(db, connection)
    capture_modes.before_start(db, connection, current_user.user_id)
    connection.status = "active"
    await _start_streaming(connection)
    
    db.commit()
    
    return {
        "connection_id": connection_id,
        "status": "active",
        "message": "Connection resumed successfully",
        "resumed_at": datetime.utcnow(),
    }


@router.post("/{connection_id}/trigger-sync", response_model=SyncTriggerResponse)
async def restart_streaming(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """Ask the capture workers to pick this connection up again. Nothing is copied twice."""
    connection = _get_connection_by_id(db, connection_id, current_user)
    capture_modes.require_possible(db, connection)
    if connection.status != "active":
        raise HTTPException(status.HTTP_409_CONFLICT, f"The connection is {connection.status}. Resume or activate it first.")
    if not _check_worker_reachable(db):
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE,
                            "No capture worker has reported in the last 90 seconds. Start one and try again.")

    rights_gate.require(db, connection)
    residency_gate.require(db, connection)
    privacy_sealed.require(db, connection)
    capture_columns.require_path(db, connection)
    await _start_streaming(connection)
    record_audit(db, "connection.restart_streaming", user=current_user, resource_type="connection",
                 resource_id=str(connection_id), details={})
    db.commit()
    return SyncTriggerResponse(connection_id=connection_id, triggered_at=datetime.utcnow(),
                               message="Asked the capture workers to stream this connection")


# ===========================
# Retry Initial Load
# ===========================

@router.post("/{connection_id}/retry-initial-load", response_model=dict,
             status_code=status.HTTP_202_ACCEPTED)
async def retry_initial_load(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """Load the tables of a connection again.

    The worker that loads them sees the request by itself: the capture worker or the connector service, or for
    a PostgreSQL destination that is written directly (snapshot_mode "inline") the older CDC consumer.
    """
    connection = _get_connection_by_id(db, connection_id, current_user)

    capture_modes.require_possible(db, connection)
    rights_gate.require(db, connection)
    residency_gate.require(db, connection)
    privacy_sealed.require(db, connection)
    capture_columns.require_path(db, connection)
    _refuse_unreadable(connection.source)
    if capture_loads.loaded_by_capture(connection):
        return _reload_by_capture(db, connection, current_user)
    capture_loads.require_loader(db, connection, again=True)

    # The CDC consumer loads a connection whose first load is not marked as done.
    connection.initial_load_completed = False
    connection.initial_load_completed_at = None
    connection.initial_load_started_at = datetime.utcnow()
    db.commit()

    record_audit(db, "connection.retry_initial_load", user=current_user, resource_type="connection",
                 resource_id=str(connection_id), details={})
    db.commit()
    return {"ok": True, "connection_id": str(connection_id), "status": "enqueued", "task_id": None,
            "message": "The CDC consumer starts to load the tables again shortly.",
            "retried_at": datetime.utcnow().isoformat()}


def _reload_by_capture(db: Session, connection: Connection, user: User) -> dict:
    """The reload button for a source that the Rust worker loads (CAPTURE_FIRST_LOAD)."""
    if connection.status != "active":
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail="Resume the connection first. Its tables are then loaded again without a reload.",
        )
    if capture_modes.mode_of(db, connection) == capture_modes.CHANGES:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=capture_modes.NOTHING_LOADED)
    tag, reloaded = capture_loads.request_reload(db, connection.source_id, user.user_id)
    others = [c for c in reloaded if c.connection_id != connection.connection_id]
    names = [c.connection_name for c in others if may_open(c, user)]
    record_audit(
        db,
        "connection.retry_initial_load",
        user=user,
        resource_type="connection",
        resource_id=str(connection.connection_id),
        details={"reload": tag, "source_id": str(connection.source_id),
                 "connections": [str(c.connection_id) for c in reloaded]},
    )
    db.commit()
    message = "The capture worker starts to load the tables again within a minute."
    if others:
        message += f" {len(others)} other connection(s) of this source are loaded again with it."
    return {
        "ok": True,
        "connection_id": str(connection.connection_id),
        "status": "enqueued",
        "task_id": tag,
        "message": message,
        "also_reloaded": names,
        "retried_at": datetime.utcnow().isoformat(),
    }


@router.get("/{connection_id}/initial-load/status", response_model=dict)
async def get_initial_load_status(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """How far the first load of a connection is. The UI polls this after a reload.

    Returns ``{"phase": "idle"|"enqueued"|"running"|"completed"|"failed", "error": ..., ...}``.
    """
    # Verify the connection exists + tenant filter (raises 404 if not).
    connection = _get_connection_by_id(db, connection_id, current_user, include_streams=False)
    conn_id_str = str(connection_id)
    by_capture = capture_loads.loaded_by_capture(connection)
    state = capture_loads.load_state(db, connection)
    # Reloading this connection reloads these too: the capture worker reads a source once.
    together = capture_loads.reloaded_together(db, connection.source_id) if by_capture else []
    # Reflect the connection's overall initial_load_completed flag too so
    # the UI can show "completed" once the worker reports done.
    conn = db.query(Connection).filter(
        Connection.connection_id == connection_id,
    ).first()
    completed = bool(getattr(conn, "initial_load_completed", False)) if conn else False
    return {
        "connection_id": conn_id_str,
        "phase": state.get("phase", "idle"),
        "task_id": state.get("task_id"),
        "partitions": state.get("partitions", 0),
        "rows_estimated": state.get("rows_estimated"),
        "error": state.get("error"),
        "started_at": state.get("started_at"),
        "updated_at": state.get("updated_at"),
        "initial_load_completed": completed,
        "reloads_with": [
            c.connection_name for c in together
            if c.connection_id != connection_id and may_open(c, current_user)
        ],
    }


@router.get("/{connection_id}/initial-load/progress", response_model=dict)
async def get_initial_load_progress(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """v1.2.29 Task 3: real-time initial-load progress + ETA. Aggregates the
    per-partition ``initial_load_checkpoints`` rows for the connection and
    returns:

      - ``phase``: idle | partitioning | enqueued | running | completed | failed
      - ``rows_written``: cumulative rows written across all partitions
      - ``rows_estimated``: sum of per-partition estimates (NULL when unknown)
      - ``progress_pct``: 0..100 (NULL when estimate unknown)
      - ``eta_seconds``: estimated seconds to completion (NULL when unknown)
      - ``throughput_rows_per_sec``: recent throughput
      - ``partitions``: [{chunk_seq, status, rows_written, rows_estimated,
                          pk_start, pk_end, last_pk, last_updated_at, progress_pct}]

    The frontend polls this every 5s while a load is in flight.
    """
    from datetime import datetime, timezone
    connection = _get_connection_by_id(db, connection_id, current_user, include_streams=False)
    conn_id_str = str(connection_id)
    by_capture = capture_loads.loaded_by_capture(connection)
    state = capture_loads.load_state(db, connection) if by_capture else {}

    # Bug fix (frontend-view OOM candidate): this used to pull EVERY
    # InitialLoadCheckpoint row for the connection into Python just to sum
    # two columns and find a min — for a large connection (many
    # tables x K partitions each), that's several thousand ORM-hydrated rows,
    # on every poll, every 5s, for as long as the load is running. The
    # aggregate numbers below are computed in SQL instead (exact regardless
    # of row count); only the per-partition DETAIL list is capped, since a
    # progress UI has no real use for thousands of individual partition rows
    # in one response.
    agg = (
        db.query(
            func.coalesce(func.sum(InitialLoadCheckpoint.rows_written), 0),
            func.coalesce(func.sum(InitialLoadCheckpoint.rows_estimated), 0),
            func.count(InitialLoadCheckpoint.rows_estimated),
            func.min(InitialLoadCheckpoint.started_at),
            func.count(InitialLoadCheckpoint.chunk_seq),
        )
        .filter(InitialLoadCheckpoint.connection_id == connection_id)
        .one()
    )
    total_written, total_estimated, estimated_count, started, partitions_total = agg
    # Bug fix (confirmed live: 500 "unsupported operand type(s) for /:
    # 'decimal.Decimal' and 'float'"): rows_written/rows_estimated are
    # BigInteger columns, but PostgreSQL's SUM() aggregate always promotes
    # bigint to numeric (overflow protection) regardless of the column's
    # declared type — SQLAlchemy hands that back as decimal.Decimal, not
    # int, even though the ORM model says BigInteger. total_written is
    # divided by a plain float (elapsed seconds) below; Decimal.__truediv__
    # doesn't accept float directly. Cast to plain int right after the
    # aggregate query, before any further arithmetic touches these values.
    total_written = int(total_written or 0)
    total_estimated = int(total_estimated or 0)
    has_estimate = estimated_count > 0

    now = datetime.now(timezone.utc)

    # Throughput: rows written since the oldest partition's started_at.
    throughput = None
    if started is not None:
        s = started if started.tzinfo else started.replace(tzinfo=timezone.utc)
        elapsed = (now - s).total_seconds()
        if elapsed > 0:
            throughput = total_written / elapsed

    progress_pct = None
    eta_seconds = None
    if has_estimate and total_estimated > 0:
        progress_pct = round(min(100.0, (total_written / total_estimated) * 100.0), 2)
        if throughput and throughput > 0 and total_written < total_estimated:
            eta_seconds = int((total_estimated - total_written) / throughput)

    # Overall phase: without a capture worker it is inferred from the checkpoint statuses (distinct values only — small result set even
    # for a huge connection, unlike pulling every row).
    phase = state.get("phase", "idle")
    if phase in ("idle", None) and not by_capture:
        statuses = {
            s for (s,) in db.query(InitialLoadCheckpoint.status)
            .filter(InitialLoadCheckpoint.connection_id == connection_id)
            .distinct()
            .all()
        }
        if statuses and all(s == "completed" for s in statuses):
            # Avoid showing fake "completed, 0 rows written" for legacy/pre-S7
            # connections where Python initial_load wrote 0 rows.
            phase = "completed" if total_written > 0 else "n/a"
        elif statuses and any(s == "failed" for s in statuses):
            phase = "failed"
        elif statuses:
            phase = "running"

    _MAX_PROGRESS_PARTITIONS_RETURNED = 500
    detail_rows = (
        db.query(InitialLoadCheckpoint)
        .filter(InitialLoadCheckpoint.connection_id == connection_id)
        .order_by(InitialLoadCheckpoint.chunk_seq)
        .limit(_MAX_PROGRESS_PARTITIONS_RETURNED)
        .all()
    )
    partitions = []
    for r in detail_rows:
        est = r.rows_estimated
        written = r.rows_written or 0
        p_pct = round(min(100.0, (written / est) * 100.0), 2) if est else None
        partitions.append({
            "chunk_seq": r.chunk_seq,
            "status": r.status,
            "rows_written": written,
            "rows_estimated": est,
            "pk_start": r.pk_start,
            "pk_end": r.pk_end,
            "last_pk": r.last_pk,
            "last_updated_at": r.last_updated_at.isoformat() if r.last_updated_at else None,
            "progress_pct": p_pct,
        })
    partitions_truncated = partitions_total > len(detail_rows)

    return {
        "connection_id": conn_id_str,
        "phase": phase,
        "rows_written": total_written,
        "rows_estimated": total_estimated if has_estimate else None,
        "progress_pct": progress_pct,
        "eta_seconds": eta_seconds,
        "throughput_rows_per_sec": round(throughput, 2) if throughput else None,
        "partitions": partitions,
        "partitions_total": partitions_total,
        "partitions_truncated": partitions_truncated,
        "updated_at": state.get("updated_at"),
    }


# ===========================
# Statistics
# ===========================

def _sink_backlog(r, sink_stream: str) -> tuple[Optional[int], Optional[float]]:
    """``(lag_events, lag_seconds)`` for a Go sink stream; None = unknown.

    The sink XDELs every entry once it is committed and acked, so what is left
    in the stream (in-flight entries included) is the backlog: XLEN alone, adding
    XPENDING would count those twice. Entry IDs start with the millisecond they
    were added, so the age of the oldest entry is the real replication lag, and it
    keeps growing when the sink is stalled or dead.
    """
    try:
        lag_events = int(r.xlen(sink_stream) or 0)
    except Exception:
        return None, None
    if lag_events == 0:
        return 0, 0.0
    try:
        oldest = r.xrange(sink_stream, count=1)
        if not oldest:  # drained between the two calls
            return 0, 0.0
        now_s, now_us = r.time()  # the Redis clock, the one that stamped the IDs
        oldest_ms = int(oldest[0][0].split("-")[0])
        return lag_events, max(0.0, round(now_s + now_us / 1e6 - oldest_ms / 1000.0, 1))
    except Exception:
        return lag_events, None


def _compute_cdc_live_stats(connection_id: str) -> dict:
    """events_per_hour/lag_seconds for a CDC-mode connection, computed from
    its Redis Stream's own consumer-group metadata.

      - events_per_hour: rolling rate between this call and the last one
        (cached in Redis itself, TTL 1h) using each group's cumulative
        entries-read counter -- reflects recent throughput, not an
        all-time average that dilutes as the stream ages.
      - lag_seconds: Redis Stream IDs embed a millisecond timestamp
        (``<ms>-<seq>``); the gap between the newest produced entry and
        the oldest "last-delivered-id" across consumer groups IS the
        real wall-clock replication lag.

    Go sink connections report ``lag_events`` and ``lag_seconds`` separately
    (see ``_sink_backlog``). Every value is None when it could not be read:
    never report 0 for "don't know".
    """
    import time as _time
    import logging as _logging
    log = _logging.getLogger(__name__)
    try:
        import json as _json
        import redis as _redis
        redis_url = getattr(settings, "REDIS_URL", "redis://localhost:6379")
        r = _redis.from_url(redis_url, decode_responses=True)

        # S7/S8: Prefer Go sink stats published to fusion:sink:stats:{id} +
        # lag from fusion:sink:stream:{id}, falling back to the legacy Python
        # stream fusion:transforms:stream:{id}.
        sink_stats_raw = r.get(f"fusion:sink:stats:{connection_id}")
        if sink_stats_raw:
            st = _json.loads(sink_stats_raw)
            events_per_hour = max(
                int(st.get("events_last_hour") or 0),
                int(float(st.get("events_per_sec") or 0) * 3600),
            )
            lag_events, lag_seconds = _sink_backlog(r, f"fusion:sink:stream:{connection_id}")
            return {
                "events_per_hour": events_per_hour,
                "events_applied": int(st.get("events_applied") or 0),
                "commits": st.get("commits"),
                "last_commit_at": st.get("last_commit_at"),
                "errors": st.get("errors"),
                "last_error": st.get("last_error") or None,
                "lag_seconds": lag_seconds,
                "lag_events": lag_events,
            }

        stream_key = f"fusion:sink:stream:{connection_id}"
        if not r.exists(stream_key):
            stream_key = f"fusion:transforms:stream:{connection_id}"
        if not r.exists(stream_key):
            return {"events_per_hour": None, "lag_seconds": None}

        groups = r.xinfo_groups(stream_key)
        total_read = sum(int(g.get("entries-read") or 0) for g in groups)

        cache_key = f"fusion:stats-cache:{connection_id}"
        now = _time.time()
        prev = r.hgetall(cache_key)
        events_per_hour = None
        if prev and prev.get("ts") and prev.get("entries_read"):
            prev_ts = float(prev["ts"])
            prev_read = int(prev["entries_read"])
            dt = now - prev_ts
            if dt > 0 and total_read >= prev_read:
                events_per_hour = int((total_read - prev_read) / dt * 3600)
        r.hset(cache_key, mapping={"ts": now, "entries_read": total_read})
        r.expire(cache_key, 3600)

        lag_seconds = None
        stream_info = r.xinfo_stream(stream_key)
        last_id = stream_info.get("last-generated-id")
        if last_id and groups:
            last_ms = int(last_id.split("-")[0])
            delivered_ms = [
                int(g["last-delivered-id"].split("-")[0])
                for g in groups if g.get("last-delivered-id")
            ]
            if delivered_ms and min(delivered_ms) > 0:
                lag_seconds = max(0.0, (last_ms - min(delivered_ms)) / 1000.0)
            elif delivered_ms:  # a group stands at 0-0, it has read nothing: the age of the oldest change that waits
                oldest = r.xrange(stream_key, count=1)
                now_s, now_us = r.time()
                lag_seconds = max(0.0, round(now_s + now_us / 1e6 - int(oldest[0][0].split("-")[0]) / 1000.0, 1)) if oldest else 0.0
        return {"events_per_hour": events_per_hour, "lag_seconds": lag_seconds}
    except Exception:
        log.exception("stats: failed to compute CDC live stats for connection=%s", connection_id)
        return {"events_per_hour": None, "lag_seconds": None, "lag_events": None}


def _initial_load_failed(db: Session, connection: Connection) -> bool:
    """True when this connection's initial load failed and has not completed since."""
    if connection.initial_load_completed:
        return False
    return db.query(InitialLoadCheckpoint.status).filter(
        InitialLoadCheckpoint.connection_id == connection.connection_id,
        InitialLoadCheckpoint.status.in_(("failed", "error")),
    ).first() is not None


@router.get("/{connection_id}/stats", response_model=ConnectionStats)
async def get_connection_stats(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """What the workers last reported for this connection. ``null`` means not reported."""
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)

    # Count streams via SQL aggregate instead of hydrating every Stream row (with its
    # JSONB column_mapping/transform_overrides blobs) -- this endpoint is polled every
    # 15s by the frontend and must stay cheap even for connections with thousands of tables.
    total_streams, active_streams = (
        db.query(
            func.count(Stream.stream_id),
            func.coalesce(func.sum(case((Stream.is_enabled.is_(True), 1), else_=0)), 0),
        )
        .filter(Stream.connection_id == connection_id)
        .one()
    )

    live = _compute_cdc_live_stats(str(connection_id))
    return ConnectionStats(
        connection_id=connection_id,
        connection_name=connection.connection_name,
        status=connection.status,
        last_sync_at=live.get("last_commit_at"),
        total_rows_synced=live.get("events_applied"),
        total_streams=total_streams,
        active_streams=active_streams,
        events_per_hour=live["events_per_hour"],
        lag_seconds=live["lag_seconds"],
        lag_events=live.get("lag_events"),
        sink_errors=live.get("errors"),
        sink_last_error=live.get("last_error"),
        commits=live.get("commits"),
        last_commit_at=live.get("last_commit_at"),
        initial_load_failed=_initial_load_failed(db, connection),
    )


@router.get("/{connection_id}/runs")
async def get_connection_runs(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """The connection's first load with its tables, as a list of one entry; empty before it starts.

    Changes after the first load are not runs: see the commits in the connection's activity.
    """
    _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    result = []

    # Bug fix (frontend-view OOM candidate): this used to pull EVERY
    # InitialLoadCheckpoint row for the connection (this endpoint is polled
    # every 3s while a run is active) just to sum/min/max/all/any over them
    # in Python — several thousand rows per poll for a large connection.
    # Compute the aggregates in SQL (exact regardless of row count); only
    # the per-table `tables` detail list below is capped.
    il_count_agg = (
        db.query(
            func.count(InitialLoadCheckpoint.checkpoint_id),
            func.coalesce(func.sum(InitialLoadCheckpoint.rows_written), 0),
            func.min(InitialLoadCheckpoint.started_at),
            func.max(InitialLoadCheckpoint.completed_at),
        )
        .filter(InitialLoadCheckpoint.connection_id == connection_id)
        .one()
    )
    checkpoint_count, total_rows, earliest_start, latest_end = il_count_agg
    total_rows = int(total_rows or 0)

    if checkpoint_count:
        done_count = (
            db.query(func.count(InitialLoadCheckpoint.checkpoint_id))
            .filter(
                InitialLoadCheckpoint.connection_id == connection_id,
                InitialLoadCheckpoint.status.in_(("done", "completed")),
            )
            .scalar()
        )
        error_count = (
            db.query(func.count(InitialLoadCheckpoint.checkpoint_id))
            .filter(
                InitialLoadCheckpoint.connection_id == connection_id,
                InitialLoadCheckpoint.status == "error",
            )
            .scalar()
        )
        all_done = done_count == checkpoint_count
        any_error = error_count > 0
        duration_sec_il = None
        if earliest_start and latest_end:
            s = earliest_start.replace(tzinfo=None) if earliest_start.tzinfo else earliest_start
            e = latest_end.replace(tzinfo=None) if latest_end.tzinfo else latest_end
            duration_sec_il = int((e - s).total_seconds())

        _MAX_TABLE_DETAILS_RETURNED = 500
        detail_checkpoints = (
            db.query(InitialLoadCheckpoint)
            .filter(InitialLoadCheckpoint.connection_id == connection_id)
            .order_by(InitialLoadCheckpoint.started_at)
            .limit(_MAX_TABLE_DETAILS_RETURNED)
            .all()
        )
        table_details = [
            {
                "table_name": c.source_table,
                "rows_inserted": int(c.rows_written or 0),
                "status": "completed" if c.status in ("done", "completed") else c.status,
                "started_at": c.started_at.isoformat() if c.started_at else None,
                "completed_at": c.completed_at.isoformat() if c.completed_at else None,
                "error": c.error,
            }
            for c in detail_checkpoints
        ]
        result.append({
            "id": f"il-{connection_id}",
            "run_type": "initial_load",
            "status": "failed" if any_error else ("completed" if all_done else "running"),
            "records_inserted": total_rows,
            "duration": duration_sec_il,
            "started_at": earliest_start.isoformat() if earliest_start else None,
            "completed_at": latest_end.isoformat() if latest_end else None,
            "tables": table_details,
            "tables_total": checkpoint_count,
            "tables_truncated": checkpoint_count > len(detail_checkpoints),
        })

    return result


# ===========================
# Stream Management
# ===========================

@router.post("/{connection_id}/streams", status_code=status.HTTP_201_CREATED, response_model=StreamResponse)
async def add_stream(
    connection_id: UUID,
    stream_data: StreamCreate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Add a new stream to connection
    
    Requires: connections:update permission
    """
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)

    # Resolve default destination schema from the connection's destination config
    dest_obj = db.query(Destination).filter(Destination.destination_id == connection.destination_id).first()
    dest_cfg = (dest_obj.connection_config if dest_obj and isinstance(dest_obj.connection_config, dict) else {})
    default_dest_schema = (dest_obj.schema_name if dest_obj else None) or dest_cfg.get("namespace") or "public"

    _refuse_lost_steps(dest_obj, stream_data.transform_steps, stream_data.primary_keys)

    # Create stream
    stream = Stream(
        connection_id=connection_id,
        stream_name=stream_data.stream_name,
        stream_namespace=stream_data.stream_namespace,
        source_table_name=stream_data.source_table_name or stream_data.stream_name,
        source_schema_name=stream_data.source_schema_name or stream_data.stream_namespace or "",
        destination_table_name=stream_data.destination_table_name or stream_data.source_table_name or stream_data.stream_name,
        # Auto-fill destination schema from destination config when not provided in request
        destination_schema_name=stream_data.destination_schema_name or default_dest_schema,
        sync_mode="cdc",
        primary_keys=stream_data.primary_keys or [],
        cursor_field=stream_data.cursor_field,
        is_enabled=stream_data.is_enabled if stream_data.is_enabled is not None else True,
        transform_overrides=stream_data.transform_steps or {},
    )
    
    transform_checks.require(db, connection, stream, stream_data.model_dump(exclude_unset=True), fresh=True)
    if connection.status == "active" and stream.is_enabled:
        capture_table_checks.require(db, connection, only=stream)
    db.add(stream)
    capture_columns.choose(db, connection, connection.source, dest_obj, stream,
                           stream_data.model_dump(include={"selected_columns", "column_mapping"}), current_user.user_id)
    residency_gate.require(db, connection, only=stream)
    privacy_sealed.require(db, connection, only=stream)
    connect_tables.refuse_shared(db, connection, current_user, [stream])
    db.commit()
    db.refresh(stream)
    
    return StreamResponse.model_validate(stream)


@router.get("/{connection_id}/streams", response_model=List[StreamResponse])
async def list_streams(
    connection_id: UUID,
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=200),
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """List streams for a connection (paginated).

    Kept for backward compatibility -- prefer GET /api/v1/streams/connections/{id}/streams,
    which returns lightweight summaries plus a total/page_count. This route still returns
    full StreamResponse objects (including JSONB transform/column-mapping blobs) per row,
    so page_size is capped at 200 to bound payload size for connections with many tables.
    """
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)

    streams = (
        db.query(Stream)
        .filter(Stream.connection_id == connection_id)
        .order_by(Stream.source_table_name)
        .offset((page - 1) * page_size)
        .limit(page_size)
        .all()
    )

    return [StreamResponse.model_validate(stream) for stream in streams]


@router.patch("/{connection_id}/streams/{stream_id}", response_model=StreamResponse)
async def update_stream(
    connection_id: UUID,
    stream_id: UUID,
    stream_data: StreamUpdate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Update stream configuration
    
    Requires: connections:update permission
    """
    # Verify connection exists and user has access
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    
    # Get stream
    stream = db.query(Stream).filter(
        Stream.stream_id == stream_id,
        Stream.connection_id == connection_id,
    ).first()
    
    if not stream:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Stream {stream_id} not found in connection {connection_id}",
        )
    
    # Update fields — map transform_steps → transform_overrides
    update_dict = stream_data.model_dump(exclude_unset=True)
    chosen = {field: update_dict.pop(field) for field in ("selected_columns", "column_mapping") if field in update_dict}
    if 'transform_steps' in update_dict or 'primary_keys' in update_dict:
        _refuse_lost_steps(db.get(Destination, connection.destination_id), update_dict.get('transform_steps', stream.transform_overrides),
                           update_dict.get('primary_keys', stream.primary_keys))
    if 'transform_steps' in update_dict:
        update_dict['transform_overrides'] = update_dict.pop('transform_steps') or {}
    transform_checks.require(db, connection, stream, stream_data.model_dump(exclude_unset=True))
    
    was_copied = stream.is_enabled
    for field, value in update_dict.items():
        setattr(stream, field, value)
    if connection.status == "active" and stream.is_enabled and not was_copied:
        capture_table_checks.require(db, connection, only=stream)
    
    capture_columns.choose(db, connection, connection.source, connection.destination, stream, chosen, current_user.user_id)
    residency_gate.require(db, connection, only=stream)
    privacy_sealed.require(db, connection, only=stream)
    if {'destination_table_name', 'destination_schema_name', 'is_enabled'} & update_dict.keys():
        connect_tables.refuse_shared(db, connection, current_user, [stream])
    db.commit()
    db.refresh(stream)
    
    return StreamResponse.model_validate(stream)


@router.delete("/{connection_id}/streams/{stream_id}", status_code=status.HTTP_204_NO_CONTENT)
async def delete_stream(
    connection_id: UUID,
    stream_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("connections:update")),
):
    """
    Delete stream from connection
    
    Requires: connections:update permission
    """
    # Verify connection exists and user has access
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    
    # Get stream
    stream = db.query(Stream).filter(
        Stream.stream_id == stream_id,
        Stream.connection_id == connection_id,
    ).first()
    
    if not stream:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Stream {stream_id} not found in connection {connection_id}",
        )
    
    db.delete(stream)
    db.commit()
