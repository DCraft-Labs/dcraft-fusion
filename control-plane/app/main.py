"""Fusion CDC Engine - Control Plane FastAPI Application"""

import asyncio
import json
import logging
import time
import uuid
from contextlib import asynccontextmanager

from fastapi import FastAPI, Request
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import JSONResponse, Response

from app.config import settings
from app.middleware.auth import AuthMiddleware
from app.middleware.tenant_isolation import TenantIsolationMiddleware
from app.api import (
    auth,
    people,
    connector_definitions,
    sources,
    destination_checks,
    destinations,
    connections,
    connection_activity,
    streams,
    alerting,
    monitoring,
    schema_evolution,
    internal,
)
from app.api import dlq, health, lake_tables, table_checks
from app.api import resource_config
from app.api import platform as platform_api

# ---------------------------------------------------------------------------
# Prometheus metrics — spec §3 requires api_request_duration_seconds and
# api_request_count; graceful fallback when prometheus_client is absent.
# ---------------------------------------------------------------------------
try:
    from prometheus_client import Counter, Histogram, generate_latest, CONTENT_TYPE_LATEST

    _api_request_duration = Histogram(
        "api_request_duration_seconds",
        "Latency of control plane API calls",
        ["method", "endpoint"],
        buckets=(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0),
    )
    _api_request_count = Counter(
        "api_request_count",
        "Number of API requests",
        ["method", "endpoint", "status"],
    )
    _PROM_AVAILABLE = True
except ImportError:
    _PROM_AVAILABLE = False
    generate_latest = None
    CONTENT_TYPE_LATEST = "text/plain"

    class _Noop:
        def labels(self, **_):
            return self
        def observe(self, v):
            pass
        def inc(self, v=1):
            pass

    _api_request_duration = _Noop()
    _api_request_count = _Noop()


# ---------------------------------------------------------------------------
# Structured JSON logging (spec §3: tenant_id, trace_id, log_level, message)
# ---------------------------------------------------------------------------
class _JsonFormatter(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        log_dict = {
            "ts": self.formatTime(record, "%Y-%m-%dT%H:%M:%S.%03dZ"),
            "level": record.levelname,
            "logger": record.name,
            "message": record.getMessage(),
            "trace_id": getattr(record, "trace_id", None),
            "tenant_id": getattr(record, "tenant_id", None),
        }
        if record.exc_info:
            log_dict["exc"] = self.formatException(record.exc_info)
        return json.dumps(log_dict, default=str)


def _configure_logging() -> None:
    handler = logging.StreamHandler()
    handler.setFormatter(_JsonFormatter())
    root = logging.getLogger()
    root.handlers.clear()
    root.addHandler(handler)
    root.setLevel(getattr(logging, settings.LOG_LEVEL, logging.INFO))


_configure_logging()
logger = logging.getLogger(__name__)


# ---------------------------------------------------------------------------
# cdc-worker direct-scaling reconcile loop (source-count/tier sized).
#
# NOT SAFE TO ENABLE IN PRODUCTION YET — see
# app/services/cdc_worker_autoscaler.py's module docstring. The real
# StatefulSet-patching action is gated behind
# CDC_WORKER_DIRECT_SCALING_ENABLED (default "false"); this loop always
# RUNS and LOGS its computation regardless, so it's dry-run/observability
# by default, not fully dormant.
#
# NOTE: a separate, parallel effort ("Phase 3b") is building an analogous
# direct-scaling reconcile loop for transform-worker/committer sized by
# queue depth. That work wasn't visible from this worktree at the time this
# was written (no such loop existed in main.py yet) — once both land, this
# and that task should likely be reconciled into one periodic-task
# registration point rather than two near-identical asyncio.create_task
# blocks in lifespan().
# ---------------------------------------------------------------------------

async def _periodic_cdc_worker_autoscale() -> None:
    """Background asyncio task: every CDC_WORKER_RECONCILE_INTERVAL_SECONDS
    (default 120s), reconciles each cdc-worker StatefulSet's replica count
    against its assigned-source count/tier weight (see
    app/services/cdc_worker_autoscaler.py)."""
    from app.services.cdc_worker_autoscaler import (
        CDC_WORKER_RECONCILE_INTERVAL_SECONDS,
        reconcile_cdc_worker_replicas,
    )

    interval_seconds = CDC_WORKER_RECONCILE_INTERVAL_SECONDS
    await asyncio.sleep(30)  # Brief startup delay before first run
    while True:
        try:
            from app.database import SessionLocal

            def _reconcile_once() -> None:
                db = SessionLocal()
                try:
                    reconcile_cdc_worker_replicas(db)
                finally:
                    db.close()

            # Bug fix (confirmed live in UAT: HPA "FailedGetResourceMetric
            # ... pods might be unready" warnings + real replica-count
            # flapping on control-plane itself, ~314 rescales/23h): this
            # used to call reconcile_cdc_worker_replicas(db) — a blocking
            # DB query plus one Kubernetes StatefulSet read per source type
            # — directly on the event loop, every 120s, unconditionally
            # (the reads still happen even with CDC_WORKER_DIRECT_SCALING_
            # ENABLED=false, since dry-run mode has to read real state to
            # log what it WOULD do). That blocked control-plane's request
            # handling — including its own readiness probe response — for
            # however long those calls took, every single tick, forever.
            # This is the exact same class of bug already fixed once for
            # ensure_committer() (see committer_provisioner.py's shared
            # ApiClient comment) — except that one only fired during large
            # connection activation, while this one fires continuously.
            # transform_scaler.py and committer_resizer.py's own _tick()
            # methods already correctly do this via run_in_executor —
            # mirroring that exact pattern here.
            await asyncio.get_event_loop().run_in_executor(None, _reconcile_once)
        except Exception as exc:
            logger.error("cdc-worker autoscale reconcile error: %s", exc, exc_info=True)

        await asyncio.sleep(interval_seconds)


# ---------------------------------------------------------------------------
# FastAPI lifespan — start/stop background tasks
# ---------------------------------------------------------------------------

@asynccontextmanager
async def lifespan(app: FastAPI):
    """Start the schema watch and scheduler on startup; cancel on shutdown.

    First prepares a new installation: connector types and the first administrator (app/seed).
    Migrations have already run in the Docker CMD by then.
    """
    try:
        from app.database import SessionLocal
        from app.seed import run_seed
        with SessionLocal() as _seed_db:
            run_seed(_seed_db)
    except Exception as exc:
        logger.error("First start: hook failed (%s)", type(exc).__name__)


    # Spec §1 (P1-7): Start the active worker scheduler
    from app.database import SessionLocal
    from app.services.scheduler import SchedulerService
    _redis = None
    try:
        import redis.asyncio as aioredis
        redis_url = settings.REDIS_URL
        if redis_url:
            _redis = aioredis.from_url(redis_url, decode_responses=True)
    except Exception:
        pass  # Redis optional for scheduler leader-election
    scheduler = SchedulerService(session_factory=SessionLocal, redis_client=_redis)
    scheduler_task = asyncio.create_task(scheduler.run(), name="scheduler")
    logger.info("Worker scheduler task started")

    autoscale_task = asyncio.create_task(
        _periodic_cdc_worker_autoscale(), name="cdc-worker-autoscale"
    )
    logger.info(
        "cdc-worker direct-scaling reconcile task started "
        "(dry-run/observability unless CDC_WORKER_DIRECT_SCALING_ENABLED=true)"
    )

    # Phase 3b: transform-worker replica autoscaling (replaces the stale
    # KEDA ScaledObject — see app/services/transform_scaler.py) and
    # ongoing per-connection Iceberg committer resizing (concurrency +
    # CPU/memory — see app/services/committer_resizer.py). Both are
    # separate asyncio background tasks, each independently
    # leader-elected (own Redis key), mirroring the scheduler above.
    from app.services.alerts.service import AlertService
    from app.services.schema_watch import SchemaWatchService
    from app.services.transform_scaler import TransformScalerService
    from app.services.committer_resizer import CommitterResizerService
    transform_scaler = TransformScalerService(redis_client=_redis)
    transform_scaler_task = asyncio.create_task(transform_scaler.run(), name="transform-scaler")
    committer_resizer = CommitterResizerService(session_factory=SessionLocal, redis_client=_redis)
    committer_resizer_task = asyncio.create_task(committer_resizer.run(), name="committer-resizer")
    logger.info("Transform-worker scaler and committer resizer tasks started")

    from app.services.platform.capture_service import CaptureSlotService
    capture_slots_task = asyncio.create_task(
        CaptureSlotService(session_factory=SessionLocal, redis_client=_redis).run(), name="capture-slots")

    schema_watch_task = asyncio.create_task(SchemaWatchService().run(), name="schema-watch")
    alert_task = asyncio.create_task(AlertService().run(), name="alerts")
    _background_tasks = [alert_task, schema_watch_task, scheduler_task, autoscale_task, transform_scaler_task, committer_resizer_task,
                         capture_slots_task]
    from app.services.platform import old_writer
    _background_tasks.append(asyncio.create_task(old_writer.run(), name="connections-not-served"))
    from app.services.table_watch import rounds as table_watch
    _background_tasks.append(asyncio.create_task(table_watch.run(), name="table-watch"))

    try:
        yield
    finally:
        for _t in _background_tasks:
            _t.cancel()
        for _t in _background_tasks:
            try:
                await _t
            except asyncio.CancelledError:
                pass
        if _redis:
            await _redis.aclose()
        logger.info("Background tasks stopped")


# Create FastAPI application
app = FastAPI(
    title="Fusion CDC Engine - Control Plane",
    description="Multi-tenant Change Data Capture Platform API",
    version="1.3.6",
    docs_url="/api/docs",
    redoc_url="/api/redoc",
    openapi_url="/api/openapi.json",
    redirect_slashes=False,
    lifespan=lifespan,
)

# Add CORS middleware
app.add_middleware(
    CORSMiddleware,
    allow_origins=settings.cors_origins_list,
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

# Add tenant isolation middleware (extracts tenant context from JWT)
app.add_middleware(TenantIsolationMiddleware)

# Convenience redirect: /docs → /api/docs (Swagger UI)
from fastapi.responses import RedirectResponse  # noqa: E402

@app.get("/docs", include_in_schema=False)
async def docs_redirect():
    return RedirectResponse(url="/api/docs")

@app.get("/openapi.json", include_in_schema=False)
async def openapi_redirect():
    return RedirectResponse(url="/api/openapi.json")

# ---------------------------------------------------------------------------
# Request middleware: structured JSON logging + Prometheus metrics + trace_id
# ---------------------------------------------------------------------------
@app.middleware("http")
async def log_requests(request: Request, call_next):
    """Emit Prometheus metrics and structured JSON logs per request."""
    trace_id = request.headers.get("X-Trace-Id") or str(uuid.uuid4())
    start_time = time.time()

    # Make trace_id available to downstream log calls via request.state
    request.state.trace_id = trace_id

    response = await call_next(request)

    duration = time.time() - start_time
    # Normalise path to avoid high-cardinality labels (strip UUIDs)
    import re
    endpoint = re.sub(
        r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
        ":id",
        request.url.path,
    )
    _api_request_duration.labels(method=request.method, endpoint=endpoint).observe(duration)
    _api_request_count.labels(
        method=request.method, endpoint=endpoint, status=str(response.status_code)
    ).inc()

    # Add trace_id to response header for client correlation
    response.headers["X-Trace-Id"] = trace_id

    logger.info(
        "%s %s %s %.3fs",
        request.method,
        request.url.path,
        response.status_code,
        duration,
        extra={"trace_id": trace_id},
    )
    return response

# Include API routers
# Auth routes (no /api/v1 prefix - public endpoints)
app.include_router(
    auth.router,
    prefix="/api/v1",
    tags=["Authentication"]
)
app.include_router(people.router, prefix="/api/v1", tags=["People"])

app.include_router(
    connector_definitions.router,
    prefix="/api/v1/connector-definitions",
    tags=["Connector Definitions"]
)

app.include_router(
    sources.router,
    prefix="/api/v1/sources",
    tags=["Sources"]
)

for part in (destinations, destination_checks):
    app.include_router(part.router, prefix="/api/v1/destinations", tags=["Destinations"])

app.include_router(
    connections.router,
    prefix="/api/v1/connections",
    tags=["Connections"]
)

app.include_router(
    connection_activity.router,
    prefix="/api/v1/connections",
    tags=["Connections"]
)

app.include_router(table_checks.router, prefix="/api/v1/connections", tags=["Connections"])

app.include_router(
    streams.router,
    prefix="/api/v1/streams",
    tags=["Streams"]
)

app.include_router(
    alerting.router,
    prefix="/api/v1",
    tags=["Alerts"]
)

app.include_router(
    monitoring.router,
    prefix="/api/v1/monitoring",
    tags=["Monitoring"]
)

app.include_router(
    schema_evolution.router,
    prefix="/api/v1/schema-evolution",
    tags=["Schema Evolution"]
)

app.include_router(
    dlq.router,
    prefix="/api/v1/dlq",
    tags=["Dead Letter Queue"]
)
app.include_router(lake_tables.router, prefix="/api/v1/lake", tags=["Lake"])

app.include_router(
    internal.router,
    prefix="/api/v1/internal",
    tags=["Internal Worker API"],
)

# Resource admission-control: pool config CRUD + admission-preview/confirm.
# The admission_router is mounted at the SAME prefix as connections.router
# (FastAPI supports multiple routers sharing a prefix) so its paths read as
# ``/api/v1/connections/{id}/admission-preview`` without adding those routes
# directly inside connections.py — keeps this feature's diff fully separate
# from the other agents' work in that file.
app.include_router(
    resource_config.router,
    prefix="/api/v1/resource-config",
    tags=["Resource Config"],
)
app.include_router(
    resource_config.admission_router,
    prefix="/api/v1/connections",
    tags=["Admission Control"],
)

# Platform modules: upkeep, privacy, cost, access, residency
platform_api.register(app)

app.include_router(health.router, tags=["Health"])

# Root endpoint
@app.get("/", tags=["Root"])
async def root():
    """API root"""
    return {
        "message": "Fusion CDC Engine - Control Plane API",
        "version": "0.1.0",
        "docs": "/api/docs",
        "health": "/health"
    }

# Global exception handler
@app.exception_handler(Exception)
async def global_exception_handler(request: Request, exc: Exception):
    """Handle all unhandled exceptions"""
    logger.error(f"Unhandled exception: {exc}", exc_info=True)
    return JSONResponse(
        status_code=500,
        content={
            "error": {
                "code": "INTERNAL_SERVER_ERROR",
                "message": "An unexpected error occurred",
                "details": str(exc) if settings.APP_ENV == "development" else None
            }
        }
    )

@app.get("/metrics", tags=["Monitoring"], include_in_schema=False)
async def metrics_endpoint():
    """Prometheus metrics endpoint — scraped by prometheus-operator."""
    if _PROM_AVAILABLE and generate_latest is not None:
        return Response(content=generate_latest(), media_type=CONTENT_TYPE_LATEST)
    return Response(content="# prometheus_client not installed\n", media_type="text/plain")


if __name__ == "__main__":
    import uvicorn
    uvicorn.run(
        "app.main:app",
        host="0.0.0.0",
        port=settings.APP_PORT,
        reload=settings.APP_ENV == "development"
    )
