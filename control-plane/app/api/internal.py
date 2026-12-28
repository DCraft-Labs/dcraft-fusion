"""
Internal Worker API — /api/v1/internal/*

Endpoints used exclusively by CDC workers (authenticated via X-Worker-Token header,
NOT the standard JWT used by the UI).

Endpoints:
  POST /api/v1/internal/workers/heartbeat
  GET  /api/v1/internal/workers/{worker_id}/sources
  GET  /api/v1/internal/workers/{worker_id}/routing
  POST /api/v1/internal/checkpoints/batch
  GET  /api/v1/internal/checkpoints/{source_id}
  GET  /api/v1/internal/connections/{connection_id}/destination-settings
  POST /api/v1/internal/table-schemas
  GET  /api/v1/internal/table-schemas/latest
  GET  /api/v1/internal/table-schemas/{schema_id}
  POST /api/v1/internal/sources/{source_id}/capture-status
"""

from __future__ import annotations

import hashlib
import hmac
import json
import logging
from datetime import datetime, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, Header, HTTPException, status
from pydantic import BaseModel as PydanticModel
from pydantic import Field
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session, object_session

from app import connectors
from app.config import settings
from app.database import get_db
from app.models.auth import AuditLog
from app.models.monitoring import CheckpointState, WorkerHeartbeat
from app.models.schema_evolution import SchemaChangeEvent
from app.models.source_destination import Source
from app.models.capture import CaptureSlot
from app.models.connector import ConnectorDefinition
from app.models.connection import Connection, Stream
from app.models.platform import TableSchema
from app.models.system import Alert
from app.api.sources import _decrypt_password
from app.services import keys as customer_keys
from app.services.platform.capture_loads import dest_needs_transform_worker as _dest_needs_transform_worker
from app.services.platform.capture_loads import reload_tags
from app.services.platform import capture_columns, capture_holds, capture_modes, capture_outbox, capture_renames, capture_source_settings, capture_tables, mongo_options, privacy_sealed, schema_statements

log = logging.getLogger(__name__)

router = APIRouter()


# ---------------------------------------------------------------------------
# Auth helper — X-Worker-Token
# ---------------------------------------------------------------------------

def _verify_worker_token(x_worker_token: str = Header(...)) -> str:
    """
    Validate the X-Worker-Token header.
    Returns the token on success; raises 401 otherwise.
    """
    if not settings.WORKER_SHARED_SECRET:
        # If no secret configured, token auth is disabled (dev/test mode)
        return x_worker_token
    if not hmac.compare_digest(x_worker_token.encode(), settings.WORKER_SHARED_SECRET.encode()):
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail="Invalid worker token",
        )
    return x_worker_token


def _key_columns(raw: Any) -> List[str]:
    """The key columns a stream was configured with, in key order. Empty when none were chosen."""
    if isinstance(raw, str):
        raw = raw.split(",")
    if isinstance(raw, dict):
        raw = list(raw.keys())
    if not isinstance(raw, list):
        return []
    return [str(k).strip() for k in raw if str(k).strip()]


def _source_block(source: Optional[Source]) -> Dict[str, Any]:
    """Source settings with the password decrypted. Only ever returned to a worker."""
    if source is None:
        return {}
    customer_keys.require(object_session(source), source.bank_id)
    return {
        "connector_type": (
            source.connector_definition.connector_type if source.connector_definition else "unknown"
        ),
        "host": source.host,
        "port": source.port,
        "database_name": source.database_name,
        "username": source.username,
        "password": _decrypt_password(source.password_encrypted or ""),
        "config": source.config or {},
        "ssh_config": source.ssh_config or {},
    }


def _destination_config(dest: Any) -> Dict[str, Any]:
    """Destination settings with the password decrypted. Only ever returned to a worker."""
    customer_keys.require(object_session(dest), dest.bank_id)
    raw = dest.connection_config or {}
    if isinstance(raw, str):
        try:
            raw = json.loads(raw)
        except ValueError:
            raw = {}
    config = dict(raw)
    encrypted = config.get("password_encrypted")
    if encrypted and not config.get("password"):
        try:
            config["password"] = _decrypt_password(encrypted)
        except Exception:
            log.error("Could not decrypt the password of destination %s", dest.destination_id)
    return config


# ---------------------------------------------------------------------------
# Schemas
# ---------------------------------------------------------------------------

class HeartbeatRequest(PydanticModel):
    worker_id: str
    worker_type: Optional[str] = None
    status: str
    ts_ms: Optional[int] = None
    events_processed: int = 0
    errors_count: int = 0
    last_error: Optional[str] = None
    cpu_usage_percent: Optional[float] = None
    memory_usage_mb: Optional[int] = None
    hostname: Optional[str] = None
    pod_name: Optional[str] = None
    worker_metadata: Dict[str, Any] = {}


class HeartbeatResponse(PydanticModel):
    ok: bool


class AssignedTable(PydanticModel):
    schema_name: str
    table_name: str
    sync_mode: Optional[str] = None
    primary_key: Optional[str] = None
    primary_keys: List[str] = []
    cursor_field: Optional[str] = None


class SourceAssignment(PydanticModel):
    source_id: str
    source_name: str
    connector_type: str
    host: str
    port: int
    database_name: str
    username: str
    password: str  # decrypted plaintext for worker use
    ssl_enabled: bool
    ssl_config: Dict[str, Any]
    ssh_config: Dict[str, Any]
    config: Dict[str, Any]
    mongo: Dict[str, str] = {}  # MongoDB: how it is reached, see mongo_options
    bank_id: str
    tenant_id: str
    assigned_tables: List[AssignedTable] = []
    # PostgreSQL: slot name -> when the control plane dropped it. A position saved before that is of no use.
    dropped_slots: Dict[str, str] = {}
    # The Rust worker does the first load of this source and reports it. `reload` is the last reload asked for.
    first_load: bool = False
    reload: Optional[str] = None
    table_reloads: List[Dict[str, Any]] = []  # see capture_tables.for_workers
    follow: bool = True  # False: nobody needs the changes, so its tables are copied without reading its log
    without_first_copy: List[str] = []  # connections that copy only changes
    page_pause_ms: int = 0
    slow_page_ms: Optional[int] = None
    decided: str = ""  # changes when somebody decided about a change of a table, see capture_holds


class CheckpointRecord(PydanticModel):
    schema_name: str
    table_name: str
    lsn: str


class CheckpointBatchRequest(PydanticModel):
    worker_id: str
    source_id: str
    checkpoints: List[CheckpointRecord]


class CheckpointBatchResponse(PydanticModel):
    upserted: int


class RoutingEntry(PydanticModel):
    schema_name: str
    table_name: str
    bank_id: str
    tenant_id: str
    source_id: str


# ---------------------------------------------------------------------------
# Heartbeat endpoint
# ---------------------------------------------------------------------------

@router.post(
    "/workers/heartbeat",
    response_model=HeartbeatResponse,
    summary="Receive worker heartbeat",
)
def worker_heartbeat(
    payload: HeartbeatRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> HeartbeatResponse:
    """
    Upsert a worker heartbeat record.  Workers call this every HEARTBEAT_INTERVAL
    seconds to signal liveness and report metrics.
    """
    existing = (
        db.query(WorkerHeartbeat)
        .filter(WorkerHeartbeat.worker_id == payload.worker_id)
        .first()
    )

    if existing:
        existing.status = payload.status
        existing.events_processed = payload.events_processed
        existing.errors_count = payload.errors_count
        existing.last_error = payload.last_error
        existing.cpu_usage_percent = payload.cpu_usage_percent
        existing.memory_usage_mb = payload.memory_usage_mb
        existing.hostname = payload.hostname
        existing.pod_name = payload.pod_name
        existing.worker_metadata = payload.worker_metadata
        existing.last_heartbeat_at = datetime.now(timezone.utc)
        if payload.last_error:
            existing.last_error_at = datetime.now(timezone.utc)
    else:
        heartbeat = WorkerHeartbeat(
            worker_id=payload.worker_id,
            worker_type=payload.worker_type or "cdc-worker",
            connection_id=None,  # not required for heartbeat
            status=payload.status,
            events_processed=payload.events_processed,
            errors_count=payload.errors_count,
            last_error=payload.last_error,
            cpu_usage_percent=payload.cpu_usage_percent,
            memory_usage_mb=payload.memory_usage_mb,
            hostname=payload.hostname,
            pod_name=payload.pod_name,
            worker_metadata=payload.worker_metadata,
            last_heartbeat_at=datetime.now(timezone.utc),
        )
        db.add(heartbeat)

    db.commit()
    # Spec §2 (P2-4): if the worker reports idle (no active sources) for consecutive
    # heartbeats, scale down the K8s deployment replica to 0.
    if payload.status in ("idle", "stopped") and payload.pod_name:
        _maybe_scale_down_worker(pod_name=payload.pod_name, worker_metadata=payload.worker_metadata or {})
    # Phase 2: piggyback the source-assignment rebalance trigger on the
    # heartbeat every worker already sends every HEARTBEAT_INTERVAL seconds
    # (simplest mechanism that actually works — see
    # source_assignment.maybe_rebalance_on_heartbeat's docstring for why a
    # full K8s watch-based reconciler was judged out of scope for this
    # pass). No-op unless this worker's StatefulSet's ready replica count
    # has changed since we last saw it. Never raises.
    try:
        from app.services.source_assignment import maybe_rebalance_on_heartbeat
        maybe_rebalance_on_heartbeat(db, payload.worker_id)
    except Exception:
        log.exception(
            "source_assignment: heartbeat-triggered rebalance check failed for worker_id=%s",
            payload.worker_id,
        )
    return HeartbeatResponse(ok=True)


def _maybe_scale_down_worker(pod_name: str, worker_metadata: dict) -> None:
    """
    Spec §2 (P2-4): attempt to scale the CDC worker Deployment to 0 replicas
    via the Kubernetes API when the worker is idle.

    Only runs when KUBERNETES_SCALE_DOWN_ENABLED=true is set and the
    kubernetes Python client is available.  Errors are logged and silently
    swallowed so the heartbeat endpoint is never disrupted.
    """
    import os
    if os.environ.get("KUBERNETES_SCALE_DOWN_ENABLED", "false").lower() != "true":
        return
    deployment_name = worker_metadata.get("deployment_name") or os.environ.get("WORKER_DEPLOYMENT_NAME", "cdc-workers")
    namespace = worker_metadata.get("namespace") or os.environ.get("WORKER_NAMESPACE", "fusion")
    try:
        from kubernetes import client as k8s_client, config as k8s_config  # type: ignore
        try:
            k8s_config.load_incluster_config()
        except Exception:
            k8s_config.load_kube_config()
        apps_v1 = k8s_client.AppsV1Api()
        apps_v1.patch_namespaced_deployment_scale(
            name=deployment_name,
            namespace=namespace,
            body={"spec": {"replicas": 0}},
        )
        import logging
        logging.getLogger(__name__).info(
            "P2-4: scaled down deployment %s/%s to 0 replicas (pod=%s idle)",
            namespace, deployment_name, pod_name,
        )
    except Exception as exc:
        import logging
        logging.getLogger(__name__).warning("P2-4: scale-down failed for %s: %s", deployment_name, exc)


# ---------------------------------------------------------------------------
# Get assigned sources
# ---------------------------------------------------------------------------

@router.get(
    "/workers/{worker_id}/sources",
    response_model=List[SourceAssignment],
    summary="Get sources assigned to a worker",
)
def get_worker_sources(
    worker_id: str,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> List[SourceAssignment]:
    """
    Return the sources this specific worker pod (`worker_id` — its own
    stable StatefulSet pod name, e.g. "<release>-cdc-worker-mysql-1") owns,
    per app/services/source_assignment.py's consistent-hash assignment
    written onto each source's config["assigned_worker_id"].

    Real per-pod filtering only kicks in once assignment has actually run
    for this worker's source-type StatefulSet (i.e. at least one of its
    sources has an assigned_worker_id). Until then — dev/local/docker-compose
    without a real Kubernetes API, or a WORKER_ID that isn't a StatefulSet
    ordinal pod name — this falls back to returning ALL active sources
    (single-worker mode), exactly as before. This keeps today's default
    (1 replica) working unchanged while making 2+ replicas actually split
    sources instead of every pod grabbing everything.
    """
    # Query all non-deleted, active sources joined with their connector definition
    from sqlalchemy.orm import joinedload
    from app.services.source_assignment import select_assigned_sources

    sources = (
        db.query(Source)
        .options(joinedload(Source.connector_definition))
        .filter(
            Source.is_deleted == False,
            Source.status.in_(["active", "draft"]),
        )
        .all()
    )

    sources = [s for s in sources if s.connector_definition is None
               or not connectors.find("source", s.connector_definition.connector_type)]  # the connect service reads these
    assigned = select_assigned_sources(sources, worker_id)

    # Build a mapping: source_id -> list of enabled streams
    source_ids = [s.source_id for s in assigned]
    enabled_streams = (
        db.query(Stream)
        .join(Connection, Connection.connection_id == Stream.connection_id)
        .filter(
            Connection.source_id.in_(source_ids),
            Connection.is_deleted == False,
            Connection.status == "active",
            Stream.is_enabled == True,
        )
        .with_entities(
            Connection.source_id,
            Stream.source_schema_name,
            Stream.source_table_name,
            Stream.sync_mode,
            Stream.primary_keys,
            Stream.cursor_field,
        )
        .all()
    )
    tables_by_source: Dict[str, List[AssignedTable]] = {}
    for row in enabled_streams:
        sid = str(row.source_id)
        keys = _key_columns(row.primary_keys)
        tables_by_source.setdefault(sid, []).append(
            AssignedTable(
                schema_name=row.source_schema_name or "",
                table_name=row.source_table_name or "",
                sync_mode=row.sync_mode,
                primary_key=",".join(keys) or None,
                primary_keys=keys,
                cursor_field=row.cursor_field,
            )
        )

    dropped_slots: Dict[UUID, Dict[str, str]] = {}
    for slot in db.query(CaptureSlot).filter(CaptureSlot.source_id.in_(source_ids), CaptureSlot.dropped_at.isnot(None)):
        dropped_slots.setdefault(slot.source_id, {})[slot.slot_name] = slot.dropped_at.astimezone(timezone.utc).isoformat()

    reloads = reload_tags(db, source_ids)
    table_reloads = capture_tables.for_workers(db, source_ids)
    followed = capture_modes.followed(db, source_ids)
    without_first_copy = capture_modes.without_first_copy(db, source_ids)
    decided = capture_holds.tags(db, source_ids)
    pace = capture_source_settings.all_of(db, source_ids)

    result: List[SourceAssignment] = []
    for s in customer_keys.usable(db, assigned):
        connector_type = (
            s.connector_definition.connector_type
            if s.connector_definition else "unknown"
        )
        first_load = settings.capture_loads_type(connector_type)
        result.append(
            SourceAssignment(
                first_load=first_load,
                reload=reloads.get(s.source_id) if first_load else None,
                table_reloads=table_reloads.get(s.source_id, []) if first_load else [],
                follow=s.source_id in followed or not first_load or str(s.source_id) not in tables_by_source,
                without_first_copy=without_first_copy.get(s.source_id, []),
                decided=decided.get(s.source_id, ""),
                page_pause_ms=pace[s.source_id].page_pause_ms if s.source_id in pace else 0,
                slow_page_ms=pace[s.source_id].slow_page_ms if s.source_id in pace else None,
                source_id=str(s.source_id),
                source_name=s.source_name,
                connector_type=connector_type,
                host=s.host,
                port=s.port,
                database_name=s.database_name,
                username=s.username,
                password=_decrypt_password(s.password_encrypted or ""),
                ssl_enabled=s.ssl_enabled,
                ssl_config=s.ssl_config or {},
                ssh_config=s.ssh_config or {},
                config=s.config or {},
                mongo=mongo_options.for_worker(s.config) if connector_type.lower().startswith("mongo") else {},
                bank_id=str(s.bank_id),
                tenant_id=str(s.sub_tenant_id),
                assigned_tables=tables_by_source.get(str(s.source_id), []),
                dropped_slots=dropped_slots.get(s.source_id, {}),
            )
        )
    return result


# ---------------------------------------------------------------------------
# Get routing table for worker
# ---------------------------------------------------------------------------

@router.get(
    "/workers/{worker_id}/routing",
    response_model=List[RoutingEntry],
    summary="Get routing table for a worker",
)
def get_worker_routing(
    worker_id: str,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> List[RoutingEntry]:
    """
    Return the routing table: list of (schema, table, bank_id, tenant_id, source_id)
    tuples that tell the worker which Redis stream key to use for each DB table.

    Currently returns one entry per active source with schema wildcard ("*").
    A future enhancement would store per-table routing in the DB.

    2026-08-28: this used to return a self-mirror entry for EVERY active/
    draft source, with no check for whether that source actually has a
    live CDC/REALTIME connection to a Postgres destination -- the only
    kind cdc_consumer.py (the reader of the legacy cdc:{bank}:{tenant}:
    {source}:{schema}:{table} stream this routing feeds) can apply to.
    Sources whose only connection is to a non-Postgres destination (e.g.
    Iceberg, via the separate transform-worker path, which has its own
    routing and never consulted this table) still got an entry here, so
    cdc-worker dutifully staged every one of their events into a stream
    cdc_consumer.py could never find a destination for. Those messages
    got read (marking them pending) but skipped without ever being
    acked, so the pending list grew without bound -- one stream reached
    19.7M unacked entries and was the dominant cause of a Redis OOM.
    Only emit the route for sources that actually have somewhere for
    cdc_consumer.py to deliver to.
    """
    from app.models.source_destination import Destination

    rows = (
        db.query(Source.source_id, Destination)
        .join(Connection, Connection.source_id == Source.source_id)
        .join(Destination, Destination.destination_id == Connection.destination_id)
        .join(ConnectorDefinition, ConnectorDefinition.connector_id == Destination.connector_definition_id)
        .filter(
            Source.is_deleted == False,
            Source.status.in_(["active", "draft"]),
            Connection.is_deleted == False,
            Connection.sync_type.in_(["CDC", "REALTIME", "cdc", "realtime"]),
            Destination.is_deleted == False,
            ConnectorDefinition.connector_type.in_(["postgres", "postgresql"]),
        )
        .all()
    )
    # cdc_consumer.py leaves the destinations of the transform-worker alone.
    postgres_source_ids = {
        source_id for source_id, dest in rows
        if not _dest_needs_transform_worker("postgres", (dest.connection_config or {}).get("snapshot_mode") or "inline")
    }

    sources = (
        db.query(Source)
        .filter(
            Source.is_deleted == False,
            Source.status.in_(["active", "draft"]),
            Source.source_id.in_(postgres_source_ids),
        )
        .all()
    )

    routing: List[RoutingEntry] = []
    for s in sources:
        # Per-table routing stored in config.routing_tables (optional)
        for entry in s.config.get("routing_tables", []):
            routing.append(
                RoutingEntry(
                    schema_name=entry.get("schema_name", "*"),
                    table_name=entry.get("table_name", "*"),
                    bank_id=str(s.bank_id),
                    tenant_id=str(s.sub_tenant_id),
                    source_id=str(s.source_id),
                )
            )
        if not s.config.get("routing_tables"):
            # Default: wildcard — matches any table in this source
            routing.append(
                RoutingEntry(
                    schema_name="*",
                    table_name="*",
                    bank_id=str(s.bank_id),
                    tenant_id=str(s.sub_tenant_id),
                    source_id=str(s.source_id),
                )
            )
    return routing


# ---------------------------------------------------------------------------
# Checkpoint batch upsert
# ---------------------------------------------------------------------------

@router.post(
    "/checkpoints/batch",
    response_model=CheckpointBatchResponse,
    summary="Batch-upsert checkpoint state from worker",
)
def upsert_checkpoints(
    payload: CheckpointBatchRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> CheckpointBatchResponse:
    """
    Accept a batch of checkpoint records from a CDC worker and upsert them
    into the `checkpoint_state` table.
    """
    count = 0
    for ckpt in payload.checkpoints:
        key_filter = (
            db.query(CheckpointState)
            .filter(
                CheckpointState.worker_id == payload.worker_id,
                CheckpointState.source_id == UUID(payload.source_id),
                CheckpointState.checkpoint_data["schema_name"].as_string() == ckpt.schema_name,
                CheckpointState.checkpoint_data["table_name"].as_string() == ckpt.table_name,
            )
            .first()
        )
        if key_filter:
            key_filter.lsn = ckpt.lsn
            key_filter.checkpoint_data = {
                **key_filter.checkpoint_data,
                "schema_name": ckpt.schema_name,
                "table_name": ckpt.table_name,
                "lsn": ckpt.lsn,
            }
            key_filter.checkpoint_at = datetime.now(timezone.utc)
        else:
            db.add(
                CheckpointState(
                    source_id=UUID(payload.source_id),
                    worker_id=payload.worker_id,
                    lsn=ckpt.lsn,
                    checkpoint_data={
                        "schema_name": ckpt.schema_name,
                        "table_name": ckpt.table_name,
                        "lsn": ckpt.lsn,
                    },
                    checkpoint_at=datetime.now(timezone.utc),
                )
            )
        count += 1

    db.commit()
    # Audit hook: checkpoint.update (worker → control-plane)
    db.add(AuditLog(
        action="checkpoint.update",
        resource_type="checkpoint",
        resource_id=UUID(payload.source_id) if payload.source_id else None,
        status="success",
        details={"worker_id": payload.worker_id, "upserted": count},
    ))
    db.commit()
    return CheckpointBatchResponse(upserted=count)


# ---------------------------------------------------------------------------
# Get checkpoints for a source
# ---------------------------------------------------------------------------

@router.get(
    "/checkpoints/{source_id}",
    summary="Get latest checkpoints for a source",
)
def get_checkpoints(
    source_id: str,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> Dict[str, str]:
    """
    Return a dict of {"{schema_name}.{table_name}": lsn} for the given source_id.
    Workers call this on startup to resume from the last committed position.
    """
    try:
        source_uuid = UUID(source_id)
    except ValueError:
        raise HTTPException(status_code=400, detail="Invalid source_id")

    records = (
        db.query(CheckpointState)
        .filter(CheckpointState.source_id == source_uuid)
        .order_by(CheckpointState.checkpoint_at.desc())
        .all()
    )

    result: Dict[str, str] = {}
    for r in records:
        if r.lsn:
            schema_name = r.checkpoint_data.get("schema_name", "")
            table_name = r.checkpoint_data.get("table_name", "")
            key = f"{schema_name}.{table_name}" if schema_name else str(r.checkpoint_id)
            if key not in result:
                result[key] = r.lsn
    return result


# ---------------------------------------------------------------------------
# Resync request — MongoDB ChangeStreamHistoryLost / resume-token expired
# ---------------------------------------------------------------------------

class ResyncRequest(PydanticModel):
    source_id: str
    schema_name: str
    table_name: str


class ResyncResponse(PydanticModel):
    ok: bool
    message: str


@router.post(
    "/resync-request",
    response_model=ResyncResponse,
    summary="Worker signals that a collection needs a full resync (e.g. ChangeStreamHistoryLost)",
)
def request_resync(
    payload: ResyncRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
):
    """
    Called by connectors (e.g. MongoDB) when the change stream history is lost
    and a full resync is required.

    Records a SchemaChangeEvent of type 'resync_required' in MANUAL_APPROVAL
    status so an operator can review and trigger the resync.
    Spec §1 (MongoDB): 'Handles errors like ChangeStreamHistoryLost by emitting an alert
    and requiring a resync'.
    """
    from datetime import datetime, timezone
    from uuid import UUID

    try:
        source_uuid = UUID(payload.source_id)
    except ValueError:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
                            detail="source_id must be a valid UUID")

    ev = SchemaChangeEvent(
        source_id=source_uuid,
        table_name=payload.table_name,
        schema_name=payload.schema_name,
        change_type="resync_required",
        old_schema=None,
        new_schema={},
        schema_diff={"reason": "ChangeStreamHistoryLost — resume token no longer valid"},
        detected_at=datetime.now(timezone.utc),
        detected_by="worker",
        is_breaking=True,
        impact_assessment={"action_required": "trigger_full_resync"},
        status="pending",
    )
    db.add(ev)
    db.commit()
    log.warning(
        "Resync required for source=%s schema=%s table=%s (event_id=%s)",
        payload.source_id, payload.schema_name, payload.table_name, ev.event_id,
    )
    return ResyncResponse(ok=True, message=f"Resync event created: {ev.event_id}")


# ---------------------------------------------------------------------------
# DDL change report — MySQL / Postgres DDL events detected by workers
# ---------------------------------------------------------------------------

class DDLChangeRequest(PydanticModel):
    source_id: str
    schema_name: str
    table_name: str
    ddl_query: str  # e.g. "ALTER TABLE orders ADD COLUMN currency VARCHAR(3)"
    change_type: str = "ddl_detected"  # column_added | column_removed | type_changed | ddl_detected
    renamed: List[List[str]] = []  # [old name, new name] of the columns that the statement renames
    breaking: Optional[bool] = None  # what the worker saw itself; left out when it only has the statement


class DDLChangeResponse(PydanticModel):
    ok: bool
    event_id: Optional[str] = None


@router.post(
    "/report-ddl-change",
    response_model=DDLChangeResponse,
    summary="Worker reports a DDL change detected in the database log",
)
def report_ddl_change(
    payload: DDLChangeRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
):
    """
    Called by CDC workers (MySQL/Postgres) when a DDL event is detected
    in the binary log or WAL.

    Creates a pending SchemaChangeEvent, which operators can approve/reject.
    For connections with AUTO_APPLY policy the normal report endpoint handles
    actual application; this endpoint is the low-level ingress from workers.

    Spec §1 (MySQL): 'Handles DDL events...by invalidating the schema cache
    and sending schema change notifications to the control plane.'
    Spec §1 (Postgres): 'Detects DDL messages...and notifies the control plane
    to trigger schema re-introspection.'
    """
    from datetime import datetime, timezone
    from uuid import UUID

    try:
        source_uuid = UUID(payload.source_id)
    except ValueError:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
                            detail="source_id must be a valid UUID")

    ev = SchemaChangeEvent(
        source_id=source_uuid,
        table_name=payload.table_name,
        schema_name=payload.schema_name,
        change_type=payload.change_type,
        old_schema=None,
        new_schema={},
        schema_diff={"ddl_query": payload.ddl_query},
        detected_at=datetime.now(timezone.utc),
        detected_by="worker-ddl-detector",
        is_breaking=schema_statements.breaks(payload.ddl_query) if payload.breaking is None else payload.breaking,
        impact_assessment={"ddl_query": payload.ddl_query},
        status="pending",
    )
    db.add(ev)
    if db.query(Source.source_id).filter(Source.source_id == source_uuid).first():
        capture_renames.note_renames(db, source_uuid, payload.schema_name, payload.table_name, [tuple(p) for p in payload.renamed if len(p) == 2])
        capture_renames.want_look(db, source_uuid, payload.schema_name, payload.table_name)
    db.commit()
    log.info(
        "DDL change recorded for source=%s table=%s.%s event_id=%s",
        payload.source_id, payload.schema_name, payload.table_name, ev.event_id,
    )
    return DDLChangeResponse(ok=True, event_id=str(ev.event_id))


# ---------------------------------------------------------------------------
# DQ Violations ingestion — called by Spark consumer (spec §5 P5-5)
# ---------------------------------------------------------------------------

class DQViolationIngestRequest(PydanticModel):
    tenant: str
    connection_id: str
    violations: List[Dict[str, Any]]
    recorded_at: Optional[str] = None


@router.post(
    "/dq-violations",
    status_code=status.HTTP_202_ACCEPTED,
    summary="Spark consumer reports DQ violations for audit logging",
)
def ingest_dq_violations(
    payload: DQViolationIngestRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
):
    """
    Persists DQ violations to audit_logs so they are queryable alongside other audit events.
    Spec §5 (P5-5): 'DQ violations must be written to the audit log, not only emitted to Prometheus.'
    """
    from datetime import datetime, timezone

    recorded_at = datetime.now(timezone.utc)
    for v in payload.violations:
        entry = AuditLog(
            username=f"spark-consumer/{payload.tenant}",
            action="dq.violation",
            resource_type="connection",
            resource_id=payload.connection_id,
            status="success",
            details={
                "tenant": payload.tenant,
                "rule_type": v.get("rule_type"),
                "column": v.get("column"),
                "message": v.get("message"),
                "recorded_at": (payload.recorded_at or recorded_at.isoformat()),
                **{k: v2 for k, v2 in v.items() if k not in ("rule_type", "column", "message")},
            },
        )
        db.add(entry)

    db.commit()
    log.info(
        "Persisted %d DQ violations for connection=%s tenant=%s",
        len(payload.violations), payload.connection_id, payload.tenant,
    )
    return {"ok": True, "persisted": len(payload.violations)}


# ---------------------------------------------------------------------------
# Run-complete callback — called by Airflow after Spark batch job (spec §5 P5-7)
# ---------------------------------------------------------------------------

class RunCompleteRequest(PydanticModel):
    connection_id: str
    status: str = "success"    # "success" | "failed"
    rows_synced: int = 0
    dag_run_id: Optional[str] = None
    error_message: Optional[str] = None


@router.post(
    "/connections/{connection_id}/run-complete",
    status_code=status.HTTP_202_ACCEPTED,
    summary="Airflow DAG reports that a batch CDC job has completed",
)
def run_complete(
    connection_id: str,
    payload: RunCompleteRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
):
    """
    Called by the Airflow `notify_run_complete` task after the Spark batch job finishes.
    Updates the Connection status and records a run-history entry.

    Spec §5 (P5-7): 'After Spark job completes, call back to control plane to update
    connection run status and last-successful-sync timestamp.'
    """
    from datetime import datetime, timezone

    try:
        conn_uuid = UUID(connection_id)
    except ValueError:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
                            detail="connection_id must be a valid UUID")

    from app.models.connection import Connection as Conn
    conn = db.query(Conn).filter(Conn.connection_id == conn_uuid,
                                  Conn.is_deleted.is_(False)).first()
    if not conn:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="Connection not found")

    now = datetime.now(timezone.utc)
    job_status = payload.status

    # Mark initial load complete on first successful run
    if job_status == "success" and not conn.initial_load_completed:
        conn.initial_load_completed = True
        conn.initial_load_completed_at = now

    # Write audit entry
    audit = AuditLog(
        username="airflow",
        action=f"connection.batch_run.{job_status}",
        resource_type="connection",
        resource_id=str(conn_uuid),
        status="success" if job_status == "success" else "error",
        details={
            "rows_synced": payload.rows_synced,
            "dag_run_id": payload.dag_run_id,
            "error_message": payload.error_message,
        },
    )
    db.add(audit)
    db.commit()

    log.info(
        "run-complete for connection=%s status=%s rows=%d",
        connection_id, job_status, payload.rows_synced,
    )
    return {"ok": True, "status": job_status}


# ---------------------------------------------------------------------------
# Transform-route resolver — used by the cdc-worker to bridge CDC events into
# the transform-worker's Redis list queue (fusion:transforms:normal).
# See cdc_worker/transform_bridge.py and transform-worker/worker.py.
# ---------------------------------------------------------------------------

class TransformRoute(PydanticModel):
    connection_id: str
    dest_connector_type: str  # says which stream the messages go to; sent without settings too
    destination: Dict[str, Any] = {}
    dest_schema: str
    dest_table: str
    primary_key: str  # format 1: key columns joined with ",", "id" when none are configured
    primary_keys: List[str] = []  # format 2: the configured key columns, empty when none are
    transform_steps: List[Dict[str, Any]] = []
    column_choice: Optional[Dict[str, Any]] = None  # columns to leave out or rename; None: copy all
    outbox: Optional[Dict[str, str]] = None  # the table is read as events; None: copied as it is
    # Bug #22 fix: without the source connector/schema info, the
    # transform-worker's _get_source_schema() received an empty dict and
    # defaulted connector_type="", producing a zero-column Arrow schema —
    # every CDC-driven Iceberg write failed with "Provided table/dataframe
    # must have at least one column". Mirrors the source block already
    # built for get_worker_sources()/SourceAssignment above.
    source: Dict[str, Any] = {}


@router.get(
    "/workers/{worker_id}/transform-route/{source_id}/{schema_name}/{table_name}",
    response_model=List[TransformRoute],
    summary="Resolve CDC event → transform-worker task route",
)
def get_transform_route(
    worker_id: str,
    source_id: str,
    schema_name: str,
    table_name: str,
    include_settings: bool = True,
    leaves_columns_out: bool = False,
    routes_events: bool = False,
    schema: Optional[str] = None,
    table: Optional[str] = None,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> List[TransformRoute]:
    """
    For a given (source_id, schema, table), return the list of active
    Connection→Destination→Stream routes that the cdc-worker should bridge
    into ``fusion:transforms:normal`` as ``cdc_transform`` tasks.

    The transform-worker's ``CDCTransformTask`` consumes these and writes to
    Postgres or Iceberg. This closes the architectural gap where the
    cdc-worker published to Redis Streams (``cdc:*``) but the transform-worker
    only reads from Redis lists (``fusion:transforms:*``).

    ``include_settings=false`` leaves out the source and destination settings,
    passwords included. Workers that send event format 2 use it, because readers
    of that format ask for the settings themselves.

    ``schema`` and ``table``: instead of the path, for a name with a slash in it.
    """
    schema_name, table_name = (schema_name if schema is None else schema), (table_name if table is None else table)
    from sqlalchemy.orm import joinedload
    from app.models.source_destination import Destination
    from app.models.connection import Connection, Stream

    try:
        src_uuid = UUID(source_id)
    except ValueError:
        raise HTTPException(status_code=400, detail="Invalid source_id")

    # Bug #22 fix: resolve the source row once so every route in this
    # response carries connector_type/host/port/creds — same shape as
    # SourceAssignment in get_worker_sources() above.
    source_row = (
        db.query(Source)
        .options(joinedload(Source.connector_definition))
        .filter(Source.source_id == src_uuid)
        .first()
    )
    source_block = _source_block(source_row) if include_settings else {}

    # Active connections for this source, with their enabled streams matching
    # the requested (schema, table). A wildcard schema ("") matches any.
    rows = (
        db.query(Connection, Stream, Destination)
        .join(Stream, Stream.connection_id == Connection.connection_id)
        .join(Destination, Destination.destination_id == Connection.destination_id)
        .filter(
            Connection.source_id == src_uuid,
            Connection.is_deleted == False,
            Connection.status == "active",
            Stream.is_enabled == True,
            Stream.source_table_name == table_name,
        )
        .all()
    )
    choices = capture_columns.applied(db, [stream.stream_id for _, stream, _ in rows])
    capture_columns.require_applied(choices.values(), leaves_columns_out)
    privacy_sealed.require_route(db, rows, old_format=include_settings)
    events = capture_outbox.rows(db, [stream.stream_id for _, stream, _ in rows])
    capture_outbox.require_applied(events, routes_events)
    # Filter by schema (allow "" / None as wildcard)
    routes: List[TransformRoute] = []
    for conn, stream, dest in rows:
        s_schema = (stream.source_schema_name or "")
        if schema_name and s_schema and s_schema != schema_name:
            continue
        # v1.2.20: route at the producer. Skip connections whose destination
        # is owned by cdc_consumer.py (Postgres with snapshot_mode=inline).
        # The transform-worker must NOT receive CDC events for those —
        # otherwise both consumers write the same event to the same
        # Postgres table (double-write bug). Iceberg / MySQL / Mongo
        # destinations and Postgres-transform_worker destinations are
        # always bridged to the transform-worker.
        dest_connector_type = (
            dest.connector_definition.connector_type
            if dest.connector_definition else "postgres"
        )
        dest_config = _destination_config(dest)
        snapshot_mode = str(dest_config.get("snapshot_mode") or "inline").lower()
        if not _dest_needs_transform_worker(dest_connector_type, snapshot_mode):
            # Postgres-inline → cdc_consumer.py owns this connection.
            continue
        keys = _key_columns(stream.primary_keys)
        # transform_overrides shape: {"transforms": [{...}, ...]}
        to = stream.transform_overrides or {}
        steps = to.get("transforms", []) if isinstance(to, dict) else []
        resolved_dest_schema = stream.destination_schema_name or dest_config.get("namespace") or "dw"
        routes.append(TransformRoute(
            connection_id=str(conn.connection_id),
            dest_connector_type=dest_connector_type,
            destination=(
                {"connector_type": dest_connector_type, "connection_config": dest_config}
                if include_settings else {}
            ),
            dest_schema=resolved_dest_schema,
            dest_table=stream.destination_table_name or table_name,
            primary_key=",".join(keys) or "id",
            primary_keys=keys,
            transform_steps=steps,
            source=source_block,
            column_choice=capture_columns.for_worker(choices.get(stream.stream_id)),
            outbox=capture_outbox.for_worker(events.get(stream.stream_id)),
        ))
    return routes


# ---------------------------------------------------------------------------
# Connection settings — event format 2 carries no passwords, so its readers ask here.
# ---------------------------------------------------------------------------

class ConnectionSettings(PydanticModel):
    """The same two blocks that format 1 messages carried."""

    connection_id: str
    destination: Dict[str, Any]
    dest_connector_type: str
    source: Dict[str, Any] = {}


@router.get(
    "/connections/{connection_id}/destination-settings",
    response_model=ConnectionSettings,
    summary="Destination settings of a connection, for readers of event format 2",
)
def get_destination_settings(
    connection_id: UUID,
    include_source: bool = False,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> ConnectionSettings:
    from app.models.source_destination import Destination

    row = (
        db.query(Connection, Destination)
        .join(Destination, Destination.destination_id == Connection.destination_id)
        .filter(Connection.connection_id == connection_id, Connection.is_deleted == False)
        .first()
    )
    if row is None:
        raise HTTPException(status_code=404, detail="Connection not found")
    conn, dest = row
    connector_type = dest.connector_definition.connector_type if dest.connector_definition else "postgres"
    source = (
        db.query(Source).filter(Source.source_id == conn.source_id).first() if include_source else None
    )
    return ConnectionSettings(
        connection_id=str(conn.connection_id),
        destination={"connector_type": connector_type, "connection_config": _destination_config(dest)},
        dest_connector_type=connector_type,
        source=_source_block(source),
    )


# ---------------------------------------------------------------------------
# Table schemas — the column list behind ``schema_id`` in event format 2.
# ---------------------------------------------------------------------------

class SchemaColumn(PydanticModel):
    name: str
    type: Literal[
        "boolean", "int", "long", "float", "double", "decimal", "date", "time",
        "timestamp", "timestamptz", "string", "binary", "struct", "list",
    ]
    nullable: bool = True
    precision: Optional[int] = None
    scale: Optional[int] = None


class SchemaValidFrom(PydanticModel):
    epoch: int = Field(ge=0)
    pos: List[int] = Field(min_length=3, max_length=3)


class TableSchemaIn(PydanticModel):
    connection_id: UUID
    source_schema: str = Field(max_length=255)
    source_table: str = Field(min_length=1, max_length=255)
    columns: List[SchemaColumn] = Field(min_length=1)
    primary_keys: List[str] = []
    valid_from: Optional[SchemaValidFrom] = None


class TableSchemaOut(PydanticModel):
    schema_id: int
    connection_id: str
    source_schema: str
    source_table: str
    columns: List[SchemaColumn]
    primary_keys: List[str]
    valid_from: Optional[SchemaValidFrom] = None


def _table_schema_out(row: TableSchema) -> TableSchemaOut:
    return TableSchemaOut(
        schema_id=row.schema_id, connection_id=str(row.connection_id),
        source_schema=row.source_schema, source_table=row.source_table,
        columns=row.columns or [], primary_keys=row.primary_keys or [], valid_from=row.valid_from,
    )


@router.post("/table-schemas", response_model=TableSchemaOut,
             summary="Register a table's column list and get its schema_id")
def register_table_schema(
    payload: TableSchemaIn,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> TableSchemaOut:
    """The same column list always gets the same ``schema_id``, however often it is sent. 423: the
    connection waits for a person to decide about the new list, and the worker has to stop there."""
    conn = db.query(Connection).filter(Connection.connection_id == payload.connection_id).first()
    if conn is None:
        raise HTTPException(status_code=404, detail="Connection not found")
    columns = [c.model_dump() for c in payload.columns]
    canonical = json.dumps({"columns": columns, "primary_keys": payload.primary_keys},
                           sort_keys=True, separators=(",", ":"))
    fingerprint = hashlib.sha256(canonical.encode()).hexdigest()
    mine = [TableSchema.connection_id == payload.connection_id, TableSchema.source_schema == payload.source_schema,
            TableSchema.source_table == payload.source_table, TableSchema.fingerprint == fingerprint]
    if row := db.query(TableSchema).filter(*mine).first():
        return _table_schema_out(row)
    capture_holds.require(db, conn, payload.source_schema, payload.source_table, columns, payload.primary_keys, fingerprint)
    db.execute(
        pg_insert(TableSchema).values(
            connection_id=payload.connection_id, source_schema=payload.source_schema,
            source_table=payload.source_table, fingerprint=fingerprint, columns=columns,
            primary_keys=payload.primary_keys,
            valid_from=payload.valid_from.model_dump() if payload.valid_from else None,
            bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id,
        ).on_conflict_do_nothing(constraint="uq_table_schemas")
    )
    db.commit()
    return _table_schema_out(db.query(TableSchema).filter(*mine).one())


@router.get("/table-schemas/latest", response_model=Optional[TableSchemaOut],
            summary="Newest column list of a table, or null")
def get_latest_table_schema(
    connection_id: UUID,
    source_schema: str,
    source_table: str,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> Optional[TableSchemaOut]:
    row = (
        db.query(TableSchema)
        .filter(TableSchema.connection_id == connection_id, TableSchema.source_schema == source_schema,
                TableSchema.source_table == source_table)
        .order_by(TableSchema.schema_id.desc())
        .first()
    )
    return _table_schema_out(row) if row else None


@router.get("/table-schemas/{schema_id}", response_model=TableSchemaOut,
            summary="Column list behind a schema_id")
def get_table_schema(
    schema_id: int,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> TableSchemaOut:
    row = db.query(TableSchema).filter(TableSchema.schema_id == schema_id).first()
    if row is None:
        raise HTTPException(status_code=404, detail="Unknown schema_id")
    return _table_schema_out(row)


# ---------------------------------------------------------------------------
# Capture status — a source that had to stop raises an alert, and closes it when it runs again.
# ---------------------------------------------------------------------------

CAPTURE_STOPPED = "capture_stopped"


class CaptureStatusIn(PydanticModel):
    status: Literal["stopped", "running"]
    reason: str = Field("", max_length=2000)


@router.post("/sources/{source_id}/capture-status", summary="A worker stopped or resumed reading a source")
def report_capture_status(
    source_id: UUID,
    payload: CaptureStatusIn,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> Dict[str, int]:
    connections = (
        db.query(Connection)
        .filter(Connection.source_id == source_id, Connection.is_deleted == False, Connection.status == "active")
        .all()
    )
    open_alerts = {
        a.connection_id: a
        for a in db.query(Alert).filter(
            Alert.connection_id.in_([c.connection_id for c in connections]),
            Alert.alert_type == CAPTURE_STOPPED, Alert.resolved == False,
        )
    }
    changed = 0
    for conn in connections:
        alert = open_alerts.get(conn.connection_id)
        if payload.status == "running":
            if alert:
                alert.resolved = True
                alert.resolved_at = datetime.now(timezone.utc)
                alert.resolution_notes = "The source is being read again"
                changed += 1
        elif alert:
            alert.message = payload.reason
        else:
            db.add(Alert(
                connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id,
                alert_type=CAPTURE_STOPPED, severity="critical",
                title=f"Copying stopped: {conn.connection_name}"[:500], message=payload.reason,
                alert_context={"source_id": str(source_id)},
            ))
            changed += 1
    db.commit()
    return {"changed": changed}


# ---------------------------------------------------------------------------
# v1.3.9 — CDC batching config resolver. The transform-worker's CDC stream
# consumer (cdc_stream_consumer.py) is keyed by connection_id, independent
# of the transform-route resolution above (which is keyed by source/schema/
# table) — this endpoint gives the consumer's per-connection read-loop the
# effective cdc_batch_mode/max_events/max_wait_minutes without duplicating
# the resolution logic (see _resolve_cdc_batch_config in app/api/connections.py).
# ---------------------------------------------------------------------------

class CDCBatchConfig(PydanticModel):
    mode: str
    max_events: int
    max_wait_minutes: float
    encrypted_tables: List[str] = []  # the older writers, which read this, cannot encrypt and must wait


@router.get(
    "/connections/{connection_id}/cdc-batch-config",
    response_model=CDCBatchConfig,
    summary="Resolve a connection's CDC batching config for the transform-worker's stream consumer",
)
def get_cdc_batch_config(
    connection_id: str,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> CDCBatchConfig:
    from app.api.connections import _resolve_cdc_batch_config

    try:
        conn_uuid = UUID(connection_id)
    except ValueError:
        raise HTTPException(status_code=400, detail="Invalid connection_id")

    conn = db.query(Connection).filter(Connection.connection_id == conn_uuid).first()
    if conn is None:
        raise HTTPException(status_code=404, detail="Connection not found")

    cfg = _resolve_cdc_batch_config(conn.resource_limits or {})
    return CDCBatchConfig(**cfg, encrypted_tables=sorted(privacy_sealed.plans(db, conn)))


# ---------------------------------------------------------------------------
# Initial-load checkpoint upsert — called by the transform-worker after each
# InitialLoadTask chunk completes (loader.py InitialLoadTask._mark_chunk_done).
# The previous worker implementation called a non-existent /internal/load-checkpoints
# endpoint and 404'd silently; this minimal implementation upserts into the
# initial_load_checkpoints table keyed by (connection_id, stream_id).
# See Gap 3 in the v1.2.16 release notes.
# ---------------------------------------------------------------------------

class LoadCheckpointRequest(PydanticModel):
    connection_id: str
    stream_id: Optional[str] = None
    source_table: Optional[str] = None
    chunk_seq: int = 0
    rows_written: int = 0
    last_pk: Optional[Any] = None
    state: str = "done"   # "done" | "running" | "failed"
    # v1.2.17: PK-bounded chunked resume fields. ``current_chunk`` is the
    # 1-based index of the chunk just completed (or in flight when
    # state="running"); ``total_chunks`` is optional and NULL when the
    # producer did not pre-count the table. ``rows_written`` is treated as
    # the *cumulative* total for the stream when ``state`` is "running" or
    # "done" (replacing the prior value), matching the worker's accounting.
    current_chunk: Optional[int] = None
    total_chunks: Optional[int] = None
    # v1.2.29 Task 3: per-partition range bounds + estimated rows for the
    # real-time progress / ETA endpoint.
    pk_start: Optional[Any] = None
    pk_end: Optional[Any] = None
    rows_estimated: Optional[int] = None


class LoadCheckpointResponse(PydanticModel):
    ok: bool
    upserted: int


@router.post(
    "/load-checkpoints",
    response_model=LoadCheckpointResponse,
    summary="Transform-worker reports initial-load chunk progress",
)
def upsert_load_checkpoint(
    payload: LoadCheckpointRequest,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> LoadCheckpointResponse:
    """Upsert a row into ``initial_load_checkpoints`` for the given
    (connection_id, stream_id, chunk_seq) composite key.

    v1.2.26: the key is now composite — ``chunk_seq`` is the partition index
    (0..K-1) of the multi-pod intra-table parallel load. Each of the K
    concurrent pods reports under its own ``chunk_seq`` so they do not stomp
    a single shared row. When a pod reports ``state="done"`` for its range,
    the endpoint checks whether ALL K ranges for the stream are completed
    and, if so, sets ``connection.initial_load_completed = True`` (the
    connection's overall initial load is done only when every partition is
    done).

    If a row already exists for the (connection, stream, chunk_seq) triple
    it is updated (rows_written is incremented, status is set to the
    reported state); otherwise a new row is inserted.
    """
    from datetime import datetime, timezone
    from uuid import UUID
    from app.models.monitoring import InitialLoadCheckpoint
    from app.models.connection import Connection as Conn

    try:
        conn_uuid = UUID(payload.connection_id)
    except (ValueError, TypeError):
        raise HTTPException(status_code=422, detail="connection_id must be a valid UUID")

    stream_uuid = None
    if payload.stream_id:
        try:
            stream_uuid = UUID(payload.stream_id)
        except (ValueError, TypeError):
            stream_uuid = None

    table = (payload.source_table or "").strip() or "unknown"

    existing = None
    if stream_uuid is not None:
        existing = (
            db.query(InitialLoadCheckpoint)
            .filter(
                InitialLoadCheckpoint.connection_id == conn_uuid,
                InitialLoadCheckpoint.stream_id == stream_uuid,
                InitialLoadCheckpoint.chunk_seq == payload.chunk_seq,
            )
            .first()
        )

    status = "completed" if payload.state == "done" else payload.state
    now = datetime.now(timezone.utc)

    if existing is not None:
        existing.rows_written = (existing.rows_written or 0) + payload.rows_written
        existing.status = status
        # v1.2.25 Bug 2.3: stamp last_updated_at on every chunk report so the
        # UI can show "last progress N seconds ago" and detect stuck loads.
        existing.last_updated_at = now
        # v1.2.17: persist chunk-resume fields so a worker restart can
        # resume from the last processed PK instead of re-doing the table.
        existing.chunk_seq = payload.chunk_seq
        if payload.last_pk is not None:
            existing.last_pk = str(payload.last_pk)
        if payload.current_chunk is not None:
            existing.current_chunk = payload.current_chunk
        if payload.total_chunks is not None:
            existing.total_chunks = payload.total_chunks
        # v1.2.29 Task 3 / v1.2.30 Defect C fix: persist range bounds + the
        # density-based estimated rows. The estimate is stamped by the worker
        # on the FIRST checkpoint for the partition (from the task payload,
        # which the producer fills at enqueue time). Never overwrite a non-null
        # rows_estimated with a later value — the old code overwrote it on every
        # report, so if a later report carried rows_written in the estimate
        # slot the progress_pct collapsed to 100% prematurely. Now we only
        # set it when the existing value is NULL/0 (first write for this
        # partition) so the original density-based estimate is preserved.
        if payload.pk_start is not None:
            existing.pk_start = str(payload.pk_start)
        if payload.pk_end is not None:
            existing.pk_end = str(payload.pk_end)
        if payload.rows_estimated is not None and (
            existing.rows_estimated is None or existing.rows_estimated == 0
        ):
            existing.rows_estimated = payload.rows_estimated
        if status == "completed":
            existing.completed_at = now
        db.commit()
        _maybe_mark_initial_load_completed(db, conn_uuid, stream_uuid)
        return LoadCheckpointResponse(ok=True, upserted=1)

    db.add(InitialLoadCheckpoint(
        connection_id=conn_uuid,
        stream_id=stream_uuid or UUID("00000000-0000-0000-0000-000000000000"),
        source_table=table,
        rows_written=payload.rows_written,
        status=status,
        started_at=now,
        last_updated_at=now,
        completed_at=now if status == "completed" else None,
        chunk_seq=payload.chunk_seq,
        last_pk=(str(payload.last_pk) if payload.last_pk is not None else None),
        current_chunk=(payload.current_chunk if payload.current_chunk is not None else 0),
        total_chunks=payload.total_chunks,
        pk_start=(str(payload.pk_start) if payload.pk_start is not None else None),
        pk_end=(str(payload.pk_end) if payload.pk_end is not None else None),
        rows_estimated=payload.rows_estimated,
    ))
    db.commit()
    _maybe_mark_initial_load_completed(db, conn_uuid, stream_uuid)
    return LoadCheckpointResponse(ok=True, upserted=1)


def _maybe_mark_initial_load_completed(db: Session, conn_uuid, stream_uuid) -> None:
    """v1.2.26: after a checkpoint upsert, check whether ALL K partitions
    (chunk_seq 0..K-1) for this stream have reached ``status='completed'``.
    If so, set ``connection.initial_load_completed = True`` (and
    ``initial_load_completed_at``) so the UI / scheduler treats the
    connection's initial load as finished.

    ``K`` is read from ``max(total_chunks)`` across the stream's checkpoint
    rows (the producer stamps every range with ``total_chunks = K``). The
    check requires both (a) at least K rows exist (all K pods have reported
    at least once) and (b) all K rows are ``completed`` — this avoids
    prematurely firing when only some pods have started.
    """
    from datetime import datetime, timezone
    from app.models.monitoring import InitialLoadCheckpoint
    from app.models.connection import Connection as Conn

    if stream_uuid is None:
        return
    try:
        rows = (
            db.query(InitialLoadCheckpoint)
            .filter(
                InitialLoadCheckpoint.connection_id == conn_uuid,
                InitialLoadCheckpoint.stream_id == stream_uuid,
            )
            .all()
        )
        if not rows:
            return
        # K = max(total_chunks) across rows (default 1 when unset — legacy).
        k_values = [int(r.total_chunks or 1) for r in rows]
        k = max(k_values) if k_values else 1
        if len(rows) < k:
            return  # not all K pods have reported yet
        completed = sum(1 for r in rows if (r.status or "") == "completed")
        if completed >= k:
            conn = db.query(Conn).filter(Conn.connection_id == conn_uuid).first()
            if conn and not conn.initial_load_completed:
                conn.initial_load_completed = True
                conn.initial_load_completed_at = datetime.now(timezone.utc)
                db.commit()
                log.info(
                    "initial_load_completed: connection=%s stream=%s — all %d partitions done",
                    conn_uuid, stream_uuid, k,
                )

                # Resource admission control: this connection's initial load
                # has genuinely completed — release its transient ledger
                # reservation NOW, whether that's early or late relative to
                # the ETA computed at admission-confirm time. No partial
                # credit, no mid-flight resizing — an explicit product
                # decision, not an oversight. Never blocks/raises: a leak
                # here just makes capacity look a bit tighter than it is,
                # not a correctness bug in the checkpoint write itself.
                try:
                    from app.services import resource_ledger as _resource_ledger
                    from app.services import resource_admission as _resource_admission

                    _resource_ledger.release_transient(str(conn_uuid))

                    # Stretch goal: feed the real observed throughput back
                    # into the ETA baseline (see loader.py's
                    # ADAPTIVE_MIN_CHUNK/MAX_CHUNK for the "adapt from
                    # observation" precedent this mirrors). Best-effort —
                    # skipped silently if we don't have enough bookkeeping
                    # (started_at / the admission block's bulk_mode) to
                    # compute a sane rate.
                    admission_meta = (conn.resource_limits or {}).get("admission") or {}
                    bulk_mode = admission_meta.get("bulk_mode")
                    started_at = conn.initial_load_started_at
                    if bulk_mode and started_at:
                        elapsed = (conn.initial_load_completed_at - started_at).total_seconds()
                        rows_written_total = sum(int(r.rows_written or 0) for r in rows)
                        _resource_admission.record_observed_throughput(
                            bulk_mode, rows_written_total, elapsed, parallelism=k,
                        )
                except Exception:
                    log.warning(
                        "resource_ledger: release_transient/record_observed_throughput failed for connection=%s",
                        conn_uuid, exc_info=True,
                    )
    except Exception:
        log.warning("_maybe_mark_initial_load_completed: failed for connection=%s stream=%s",
                    conn_uuid, stream_uuid, exc_info=True)


# ---------------------------------------------------------------------------
# v1.2.17: GET the last checkpoint for a (connection_id, stream_id) pair so
# the transform-worker can resume a chunked initial load from the last
# processed PK after a restart / OOM-kill. Returns 404 when no checkpoint
# row exists yet (first run).
# ---------------------------------------------------------------------------

class LoadCheckpointSnapshot(PydanticModel):
    connection_id: str
    stream_id: Optional[str] = None
    source_table: Optional[str] = None
    status: str
    rows_written: int
    chunk_seq: int
    last_pk: Optional[Any] = None
    current_chunk: int
    total_chunks: Optional[int] = None


@router.get(
    "/load-checkpoints/last/{connection_id}/{stream_id}/{chunk_seq}",
    response_model=LoadCheckpointSnapshot,
    summary="Fetch last initial-load checkpoint for a partition (v1.2.26 composite key)",
)
def get_last_load_checkpoint(
    connection_id: str,
    stream_id: str,
    chunk_seq: int,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> LoadCheckpointSnapshot:
    """Return the ``initial_load_checkpoints`` row for the given
    (connection_id, stream_id, chunk_seq) composite key. The transform-worker
    calls this at the start of an ``initial_load`` task to decide whether to
    resume from ``last_pk`` or start from the partition's lower bound.

    v1.2.26: ``chunk_seq`` is the partition index (0..K-1) of the multi-pod
    intra-table parallel load. Each pod resumes its own range's checkpoint.
    """
    from uuid import UUID
    from app.models.monitoring import InitialLoadCheckpoint

    try:
        conn_uuid = UUID(connection_id)
    except (ValueError, TypeError):
        raise HTTPException(status_code=422, detail="connection_id must be a valid UUID")
    try:
        stream_uuid = UUID(stream_id)
    except (ValueError, TypeError):
        raise HTTPException(status_code=422, detail="stream_id must be a valid UUID")

    row = (
        db.query(InitialLoadCheckpoint)
        .filter(
            InitialLoadCheckpoint.connection_id == conn_uuid,
            InitialLoadCheckpoint.stream_id == stream_uuid,
            InitialLoadCheckpoint.chunk_seq == chunk_seq,
        )
        .first()
    )
    if row is None:
        raise HTTPException(status_code=404, detail="no checkpoint for this stream/chunk_seq")
    return LoadCheckpointSnapshot(
        connection_id=str(row.connection_id),
        stream_id=str(row.stream_id),
        source_table=row.source_table,
        status=row.status,
        rows_written=row.rows_written or 0,
        chunk_seq=row.chunk_seq or 0,
        last_pk=row.last_pk,
        current_chunk=row.current_chunk or 0,
        total_chunks=row.total_chunks,
    )


@router.get(
    "/load-checkpoints/last/{connection_id}/{stream_id}",
    response_model=LoadCheckpointSnapshot,
    summary="Fetch last initial-load checkpoint for resume (v1.2.17 legacy)",
)
def get_last_load_checkpoint_legacy(
    connection_id: str,
    stream_id: str,
    db: Session = Depends(get_db),
    _token: str = Depends(_verify_worker_token),
) -> LoadCheckpointSnapshot:
    """Legacy v1.2.17 endpoint — returns the chunk_seq=0 row for the given
    (connection_id, stream_id) pair. Kept for backward compatibility with
    older workers; the v1.2.26 worker uses the 3-segment composite-key
    route above.
    """
    from uuid import UUID
    from app.models.monitoring import InitialLoadCheckpoint

    try:
        conn_uuid = UUID(connection_id)
    except (ValueError, TypeError):
        raise HTTPException(status_code=422, detail="connection_id must be a valid UUID")
    try:
        stream_uuid = UUID(stream_id)
    except (ValueError, TypeError):
        raise HTTPException(status_code=422, detail="stream_id must be a valid UUID")

    row = (
        db.query(InitialLoadCheckpoint)
        .filter(
            InitialLoadCheckpoint.connection_id == conn_uuid,
            InitialLoadCheckpoint.stream_id == stream_uuid,
            InitialLoadCheckpoint.chunk_seq == 0,
        )
        .first()
    )
    if row is None:
        # Fall back to the first row for the stream (pre-v1.2.26 single-row data).
        row = (
            db.query(InitialLoadCheckpoint)
            .filter(
                InitialLoadCheckpoint.connection_id == conn_uuid,
                InitialLoadCheckpoint.stream_id == stream_uuid,
            )
            .order_by(InitialLoadCheckpoint.chunk_seq.asc())
            .first()
        )
    if row is None:
        raise HTTPException(status_code=404, detail="no checkpoint for this stream")
    return LoadCheckpointSnapshot(
        connection_id=str(row.connection_id),
        stream_id=str(row.stream_id),
        source_table=row.source_table,
        status=row.status,
        rows_written=row.rows_written or 0,
        chunk_seq=row.chunk_seq or 0,
        last_pk=row.last_pk,
        current_chunk=row.current_chunk or 0,
        total_chunks=row.total_chunks,
    )
