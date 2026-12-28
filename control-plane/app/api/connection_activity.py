"""Dashboard data for one connection: committed-change activity (from the sink) and a merged event timeline.

Mounted next to the connection routes, with the same authentication and tenant scoping. Everything returned here is
read from the database or from Redis; what was never recorded is absent.
"""

import json
import logging
from datetime import datetime, timezone
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from sqlalchemy import func, or_
from sqlalchemy.orm import Session

from app.api.connections import _get_connection_by_id
from app.api.schema_evolution import changes_of_connection
from app.auth.dependencies import get_current_user
from app.config import settings
from app.database import get_db
from app.models.auth import AuditLog, User
from app.models.connection import Connection, Stream
from app.models.monitoring import ConnectionRun, InitialLoadCheckpoint
from app.models.schema_evolution import SchemaChangeEvent
from app.models.system import Alert

log = logging.getLogger(__name__)

router = APIRouter()

_DONE = ("done", "completed")
_FAILED = ("failed", "error")

_AUDIT_MESSAGES = {
    "connection.create": "Connection created",
    "connection.update": "Connection settings updated",
    "connection.sync": "Sync triggered manually",
    "connection.retry_initial_load": "Initial load retry requested",
    "connection.retry_initial_load.enqueued": "Initial load retry queued",
    "connection.batch_run.success": "Batch run succeeded",
    "connection.batch_run.failure": "Batch run failed",
    "connection.copy_mode": "The way of copying was changed",
    "connection.copy_again": "A new copy was started",
    "connection.reload_tables": "Tables were asked to load again",
    "connection.decide_change": "Decided on a changed table",
}


def _redis():
    import redis

    return redis.from_url(getattr(settings, "REDIS_URL", "redis://localhost:6379"), decode_responses=True)


# ===========================
# Activity
# ===========================

def _stream_sources(db: Session, connection: Connection, activity: dict) -> dict:
    """{destination "ns.name": source "schema.name"} for the tables in the sink's payload.

    CDC tasks do not carry the source table name, so renamed tables are mapped back through the stream
    configuration (same destination naming rule as the worker's transform route). Ambiguous names are left alone.
    """
    reported = {t["destination_table"]: t["table"] for t in activity.get("tables") or []}
    if not reported:
        return {}
    names = {dest.rsplit(".", 1)[-1] for dest in reported}
    config = (connection.destination.connection_config if connection.destination else None) or {}
    namespace = (config.get("namespace") if isinstance(config, dict) else None) or "dw"
    rows = (
        db.query(
            Stream.source_schema_name, Stream.source_table_name,
            Stream.destination_schema_name, Stream.destination_table_name,
        )
        .filter(
            Stream.connection_id == connection.connection_id,
            or_(Stream.destination_table_name.in_(names), Stream.source_table_name.in_(names)),
        )
        .all()
    )
    found: dict = {}
    for src_schema, src_table, dst_schema, dst_table in rows:
        dest = f"{dst_schema or namespace}.{dst_table or src_table}"
        if dest not in reported:
            continue
        schema = src_schema or reported[dest].rsplit(".", 1)[0]
        found.setdefault(dest, set()).add(f"{schema}.{src_table}")
    return {dest: next(iter(s)) for dest, s in found.items() if len(s) == 1}


@router.get("/{connection_id}/activity", response_model=dict)
def get_connection_activity(
    connection_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """Per-minute inserts/updates/deletes, per-table last hour and recent commits, as last reported by the sink."""
    connection = _get_connection_by_id(db, connection_id, current_user, include_streams=False)
    try:
        raw = _redis().get(f"fusion:sink:activity:{connection_id}")
        activity = json.loads(raw) if raw else None
    except Exception:
        log.exception("activity: cannot read sink activity for connection=%s", connection_id)
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail="Activity is unavailable")
    if activity is None:
        return {"available": False, "updated_at": None, "minutes": [], "tables": [], "commits": []}

    sources = _stream_sources(db, connection, activity)
    tables = activity.get("tables") or []
    for t in tables:
        t["table"] = sources.get(t["destination_table"], t["table"])
    commits = activity.get("commits") or []
    for commit in commits:
        for t in commit.get("tables") or []:
            dest = t.pop("destination_table", None)
            t["table"] = sources.get(dest, t["table"])
    return {
        "available": True,
        "updated_at": activity.get("updated_at"),
        "minutes": activity.get("minutes") or [],
        "tables": tables,
        "commits": commits,
    }


# ===========================
# Events
# ===========================

def _utc(value) -> datetime | None:
    """Aware UTC datetime from a column value or ISO string; naive values are already UTC."""
    if value is None or value == "":
        return None
    if isinstance(value, str):
        value = datetime.fromisoformat(value.replace("Z", "+00:00"))
    return value.replace(tzinfo=timezone.utc) if value.tzinfo is None else value.astimezone(timezone.utc)


def _event(at, kind: str, severity: str, message: str) -> dict | None:
    at = _utc(at)
    return None if at is None else {"at": at, "kind": kind, "severity": severity, "message": message}


def _schema_change_events(db: Session, connection: Connection, limit: int) -> list:
    rows = (
        db.query(SchemaChangeEvent)
        .filter(changes_of_connection(db, connection))
        .order_by(SchemaChangeEvent.detected_at.desc())
        .limit(limit)
        .all()
    )
    out = []
    for r in rows:
        table = f"{r.schema_name}.{r.table_name}" if r.schema_name else r.table_name
        severity = "error" if r.change_type == "resync_required" else "warning" if r.is_breaking else "info"
        out.append(_event(r.detected_at, "schema_change", severity,
                          f"{r.change_type.replace('_', ' ').capitalize()} on {table} ({r.status})"))
    return out


def _alert_events(db: Session, connection: Connection, limit: int) -> list:
    rows = (
        db.query(Alert)
        .filter(Alert.connection_id == connection.connection_id)
        .order_by(Alert.triggered_at.desc())
        .limit(limit)
        .all()
    )
    severities = {"critical": "error", "error": "error", "high": "error", "warning": "warning", "medium": "warning"}
    return [
        _event(r.triggered_at, "alert", severities.get((r.severity or "").lower(), "info"),
               f"{r.title}: {r.message}" if r.message and r.message != r.title else r.title)
        for r in rows
    ]


def _initial_load_events(db: Session, connection: Connection, limit: int) -> list:
    cp = InitialLoadCheckpoint
    mine = cp.connection_id == connection.connection_id
    total, started, finished, written = (
        db.query(func.count(cp.checkpoint_id), func.min(cp.started_at), func.max(cp.completed_at),
                 func.sum(cp.rows_written))
        .filter(mine)
        .one()
    )
    out = []
    if total:
        out.append(_event(started, "initial_load", "info", "Initial load started"))
        done = db.query(func.count(cp.checkpoint_id)).filter(mine, cp.status.in_(_DONE)).scalar()
        if done == total:
            out.append(_event(finished, "initial_load", "info",
                              f"Initial load finished: {int(written or 0):,} rows"))
        failed = (
            db.query(cp).filter(mine, cp.status.in_(_FAILED))
            .order_by(cp.started_at.desc()).limit(limit).all()
        )
        for r in failed:
            out.append(_event(r.last_updated_at or r.completed_at or r.started_at, "initial_load", "error",
                              f"Initial load failed for {r.source_table}" + (f": {r.error}" if r.error else "")))
    else:
        # no per-table checkpoints: fall back to the first-sync runs
        runs = (
            db.query(ConnectionRun)
            .filter(ConnectionRun.connection_id == connection.connection_id)
            .order_by(ConnectionRun.started_at.desc())
            .limit(100)
            .all()
        )
        for r in runs:
            if not (r.run_config or {}).get("is_first_sync"):
                continue
            out.append(_event(r.started_at, "initial_load", "info", "Initial load started"))
            if r.status == "completed":
                out.append(_event(r.completed_at, "initial_load", "info", "Initial load finished"))
            elif r.status == "failed":
                out.append(_event(r.completed_at or r.started_at, "initial_load", "error",
                                  "Initial load failed" + (f": {r.error_message}" if r.error_message else "")))
        if not out:
            out.append(_event(connection.initial_load_started_at, "initial_load", "info", "Initial load started"))
            out.append(_event(connection.initial_load_completed_at, "initial_load", "info", "Initial load finished"))

    return out


def _sink_error_events(connection: Connection) -> list:
    """The sink's most recent error. Older sinks do not say when it happened, so nothing is reported for them."""
    try:
        raw = _redis().get(f"fusion:sink:stats:{connection.connection_id}")
        stats = json.loads(raw) if raw else {}
        if not stats.get("last_error"):
            return []
        return [_event(stats.get("last_error_at"), "sink_error", "error", stats["last_error"])]
    except Exception:
        log.warning("events: cannot read sink stats for connection=%s", connection.connection_id, exc_info=True)
        return []


def _connection_events(db: Session, connection: Connection, limit: int) -> list:
    rows = (
        db.query(AuditLog)
        .filter(AuditLog.resource_type == "connection", AuditLog.resource_id == connection.connection_id)
        .order_by(AuditLog.created_at.desc())
        .limit(limit)
        .all()
    )
    out = []
    for r in rows:
        message = _AUDIT_MESSAGES.get(r.action, r.action)
        if r.error_message:
            message = f"{message}: {r.error_message}"
        out.append(_event(r.created_at, "connection", "info" if r.status == "success" else "error", message))
    if not any(r.action == "connection.create" for r in rows) and len(rows) < limit:
        out.append(_event(connection.created_at, "connection", "info", "Connection created"))
    return out


@router.get("/{connection_id}/events", response_model=list)
def get_connection_events(
    connection_id: UUID,
    limit: int = Query(50, ge=1, le=200),
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """Schema changes, alerts, initial load, the sink's last error and connection actions, newest first."""
    connection = _get_connection_by_id(db, connection_id, current_user, include_relations=False)
    events = [
        *_schema_change_events(db, connection, limit),
        *_alert_events(db, connection, limit),
        *_initial_load_events(db, connection, limit),
        *_sink_error_events(connection),
        *_connection_events(db, connection, limit),
    ]
    newest = sorted((e for e in events if e), key=lambda e: e["at"], reverse=True)[:limit]
    return [{**e, "at": e["at"].isoformat()} for e in newest]
