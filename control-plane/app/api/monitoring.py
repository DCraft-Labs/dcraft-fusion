"""Monitoring API endpoints"""

import json
import os
import ssl
import urllib.request
from datetime import datetime, timezone
from uuid import UUID

from fastapi import APIRouter, Depends, Query
from sqlalchemy.orm import Session

from app.api.connections import _get_connection_by_id
from app.auth.dependencies import get_current_superuser, get_current_user
from app.config import CAPTURE_SOURCE_TYPES, settings
from app.database import get_db
from app.services import load_dead_letters, monitoring_scope
from app.models.monitoring import (
    CheckpointState,
    WorkerHeartbeat,
)

_K8S_API = "https://kubernetes.default.svc.cluster.local"
_SA_TOKEN = "/var/run/secrets/kubernetes.io/serviceaccount/token"
_SA_CA = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
_SA_NAMESPACE = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"


def _resolve_k8s_namespace(sa_ns_path: str = _SA_NAMESPACE) -> str:
    env_ns = os.getenv("K8S_NAMESPACE", "").strip()
    if env_ns:
        return env_ns
    try:
        with open(sa_ns_path) as f:
            ns = f.read().strip()
            if ns:
                return ns
    except OSError:
        pass
    return "fusion"


_K8S_NAMESPACE = _resolve_k8s_namespace()


def _k8s_get(path: str) -> dict:
    """Call the Kubernetes API using the pod's service account credentials."""
    try:
        with open(_SA_TOKEN) as f:
            token = f.read().strip()
        ctx = ssl.create_default_context(cafile=_SA_CA)
        req = urllib.request.Request(
            f"{_K8S_API}{path}",
            headers={"Authorization": f"Bearer {token}"},
        )
        with urllib.request.urlopen(req, context=ctx, timeout=5) as resp:
            return json.loads(resp.read())
    except Exception as exc:
        return {"error": str(exc)}

router = APIRouter()


# ============================================================================
# Helpers
# ============================================================================

def _check_redis() -> bool:
    """Try to ping Redis. Returns True if reachable."""
    try:
        import redis as redis_lib  # imported lazily to avoid hard dep at startup
        r = redis_lib.from_url(settings.REDIS_URL, socket_connect_timeout=2)
        r.ping()
        return True
    except Exception:
        return False


def _dead_letter_count(own=None) -> int:
    """v1.2.25 Task 6: count tasks in the dead-letter list.

    Returns -1 when Redis is unreachable so the health endpoint can
    distinguish "Redis down" from "0 dead-lettered tasks".
    """
    try:
        if own is not None:
            return sum(number for connection_id, number in load_dead_letters.counts().items() if connection_id in own)
        import redis as redis_lib
        r = redis_lib.from_url(settings.REDIS_URL, socket_connect_timeout=2)
        return int(r.llen(load_dead_letters.DEAD))
    except Exception:
        return -1


def _check_db(db: Session) -> bool:
    """Try a trivial DB query. Returns True if reachable."""
    try:
        db.execute(
            __import__("sqlalchemy").text("SELECT 1")
        )
        return True
    except Exception:
        return False

def _seed_health() -> str:
    """How preparing the database went at start-up. See ``app.seed.get_seed_status``."""
    try:
        from app.seed import get_seed_status
        return get_seed_status()
    except Exception:
        return "not_run"


# ============================================================================
# Endpoints
# ============================================================================

def _sink_keys(r, own) -> list:
    if own is not None:
        return [f"fusion:sink:stats:{connection_id}" for connection_id in sorted(own) if r.get(f"fusion:sink:stats:{connection_id}")]
    keys, cursor = [], 0
    while True:
        cursor, found = r.scan(cursor=cursor, match="fusion:sink:stats:*", count=200)
        keys += found
        if not cursor:
            return list(dict.fromkeys(keys))


def _aggregate_sink_metrics(own=None) -> dict:
    """Add up the live Go sink stats, of every connection or of the given ones."""
    try:
        import json as _json
        import redis as redis_lib
        r = redis_lib.from_url(settings.REDIS_URL, socket_connect_timeout=2, decode_responses=True)
        keys = _sink_keys(r, own)
        if not keys:
            return {"active_sinks": 0, "events_per_second": 0.0, "events_last_hour": 0, "events_applied": 0, "lag_events": 0, "lag_seconds": None, "errors": 0}
        eps = 0.0
        ev_hr = 0
        ev_applied = 0
        lag_events = 0
        errors = 0
        for k in keys:
            raw = r.get(k)
            if not raw:
                continue
            st = _json.loads(raw)
            eps += float(st.get("events_per_sec") or 0)
            ev_hr += int(st.get("events_last_hour") or 0)
            ev_applied += int(st.get("events_applied") or 0)
            errors += int(st.get("errors") or 0)
            cid = k.split("fusion:sink:stats:", 1)[-1]
            skey = f"fusion:sink:stream:{cid}"
            try:
                lag_events += int(r.xlen(skey) or 0)
                pinfo = r.xpending(skey, "transform-workers")
                if isinstance(pinfo, dict):
                    lag_events += int(pinfo.get("pending") or 0)
            except Exception:
                pass
        return {
            "active_sinks": len(keys),
            "events_per_second": round(eps, 2),
            "events_last_hour": ev_hr,
            "events_applied": ev_applied,
            "lag_events": lag_events,
            "lag_seconds": 0.0 if lag_events == 0 else round(lag_events / max(eps, 1.0), 1),
            "errors": errors,
        }
    except Exception:
        return {"active_sinks": 0, "events_per_second": 0.0, "events_last_hour": 0, "events_applied": 0, "lag_events": 0, "lag_seconds": None, "errors": 0}


@router.get("/health")
async def system_health(
    db: Session = Depends(get_db),
    user=Depends(monitoring_scope.signed_in),
):
    """System health check — pings DB and Redis.

    Also surfaces the last auto-seed outcome and the dead-letter task count
    so operators can detect a failed self-healing seed or a stuck task
    without scraping logs. Without a sign-in the answer is only the ``status``.
    """
    db_healthy = _check_db(db)
    redis_healthy = _check_redis()
    overall = "healthy" if (db_healthy and redis_healthy) else "degraded"
    if user is None:
        return {"status": overall}
    seed_status = _seed_health()
    # The figures say what the customers' data does: everybody but a superuser gets only those of
    # their own connections.
    dead_letter, sink_metrics = None, None
    if db_healthy:
        own = monitoring_scope.own_connections(db, user)
        dead_letter = _dead_letter_count(own)
        sink_metrics = _aggregate_sink_metrics(own) if redis_healthy else None

    return {
        "status": overall,
        "services": {
            "database": "healthy" if db_healthy else "unhealthy",
            "redis": "healthy" if redis_healthy else "unhealthy",
            "seed": seed_status,
            "dead_letter": dead_letter,
        },
        "sink_metrics": sink_metrics,
        "checked_at": datetime.now(timezone.utc).isoformat(),
    }


@router.get("/connections/{connection_id}/checkpoints")
async def list_checkpoints(
    connection_id: UUID,
    db: Session = Depends(get_db),
    user=Depends(get_current_user),
):
    """How far capture of a connection's source has got, one entry per worker and table."""
    connection = _get_connection_by_id(db, connection_id, user, include_relations=False)
    checkpoints = (
        db.query(CheckpointState)
        .filter(CheckpointState.source_id == connection.source_id)
        .order_by(CheckpointState.checkpoint_at.desc())
        .all()
    )
    return {
        "checkpoints": [
            {
                "checkpoint_id": str(c.checkpoint_id),
                "source_id": str(c.source_id),
                "stream_id": str(c.stream_id) if c.stream_id else None,
                "worker_id": c.worker_id,
                "binlog_file": c.binlog_file,
                "binlog_position": c.binlog_position,
                "lsn": c.lsn,
                "resume_token": c.resume_token,
                "checkpoint_data": c.checkpoint_data,
                "checkpoint_at": c.checkpoint_at.isoformat(),
            }
            for c in checkpoints
        ]
    }


@router.get("/copying")
async def who_copies(user=Depends(get_current_user)):
    """The source types the capture worker loads and follows. The forms need it to say which options act."""
    return {"capture_loads": sorted(name for name in CAPTURE_SOURCE_TYPES if settings.capture_loads_type(name))}


@router.get("/workers")
async def list_workers(
    db: Session = Depends(get_db),
    user=Depends(get_current_user),
):
    """Worker heartbeats: all of them for a superuser, else those that serve the person's customer."""
    workers = (
        db.query(WorkerHeartbeat)
        .order_by(WorkerHeartbeat.last_heartbeat_at.desc())
        .all()
    )
    own = monitoring_scope.own_connections(db, user)
    found = [
        {
            "heartbeat_id": str(w.heartbeat_id),
            "worker_id": w.worker_id,
            "worker_type": w.worker_type,
            "connection_id": str(w.connection_id) if w.connection_id else None,
            "status": w.status,
            "last_heartbeat_at": w.last_heartbeat_at.isoformat(),
            "hostname": w.hostname,
            "pod_name": w.pod_name,
            "events_processed": w.events_processed,
            "errors_count": w.errors_count,
            "last_error": w.last_error,
        }
        for w in workers
    ]
    return {"workers": [seen for seen in (monitoring_scope.worker(w, own) for w in found) if seen]}


@router.get("/pods")
async def list_pods(
    db: Session = Depends(get_db),
    user=Depends(get_current_user),
):
    """The pods of the fusion namespace via the k8s API: all for a superuser, else the person's own committers."""
    own = monitoring_scope.own_connections(db, user)
    scope = "all" if own is None else "own"
    data = _k8s_get(f"/api/v1/namespaces/{_K8S_NAMESPACE}/pods")
    if "error" in data:
        # Return empty list — k8s API not reachable (e.g. running outside k8s)
        return {"pods": [], "error": data["error"] if own is None else "The cluster could not be asked for its pods.", "scope": scope}
    pods = []
    for item in data.get("items", []):
        meta = item.get("metadata", {})
        status_obj = item.get("status", {})
        containers = status_obj.get("containerStatuses", [])
        ready = all(c.get("ready", False) for c in containers) if containers else False
        phase = status_obj.get("phase", "Unknown")
        start_time = meta.get("creationTimestamp")
        pods.append({
            "name": meta.get("name"),
            "phase": phase,
            "ready": ready,
            "start_time": start_time,
            "node": item.get("spec", {}).get("nodeName"),
            "restart_count": sum(c.get("restartCount", 0) for c in containers),
        })
    return {"pods": monitoring_scope.pods(pods, own), "scope": scope}


@router.get("/logs/{pod_name}")
async def get_pod_logs(
    pod_name: str,
    lines: int = Query(100, ge=1, le=1000),
    user=Depends(get_current_superuser),
):
    """Fetch the last N log lines from a pod in the fusion namespace.

    Superusers only: the logs of a pod hold what the work of every customer wrote."""
    # k8s log endpoint returns plain text, NOT JSON — use raw fetch directly
    try:
        with open(_SA_TOKEN) as f:
            token = f.read().strip()
        ctx = ssl.create_default_context(cafile=_SA_CA)
        url = (
            f"{_K8S_API}/api/v1/namespaces/{_K8S_NAMESPACE}/pods/{pod_name}/log"
            f"?tailLines={lines}&timestamps=true"
        )
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}"})
        with urllib.request.urlopen(req, context=ctx, timeout=10) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
        log_lines = [line for line in raw.splitlines() if line.strip()]
        return {"pod": pod_name, "lines": log_lines}
    except FileNotFoundError:
        return {"pod": pod_name, "lines": [], "error": "Service account token not found — not running inside a Kubernetes pod"}
    except Exception as exc:
        return {"pod": pod_name, "lines": [], "error": str(exc)}
