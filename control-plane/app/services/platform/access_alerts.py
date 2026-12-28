"""One open alert per problem: opened, kept up to date, and closed again when the problem is gone."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, Optional
from uuid import UUID

from sqlalchemy import func, select
from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.system import Alert


def _open(db: Session, kind: str, key: str) -> Optional[Alert]:
    # Two copies of the control plane may look at the same time; without this both would open one.
    db.execute(select(func.pg_advisory_xact_lock(func.hashtext(f"alert:{kind}:{key}"))))
    return (db.query(Alert).filter(Alert.alert_type == kind, Alert.resolved.is_(False),
                                   Alert.alert_context["key"].astext == key)
            .order_by(Alert.triggered_at.desc()).first())


def raise_(db: Session, kind: str, key: str, *, severity: str, title: str, message: str,
           bank_id: Optional[UUID] = None, connection: Optional[Connection] = None,
           context: Optional[Dict[str, Any]] = None) -> None:
    """Joins the caller's transaction."""
    alert = _open(db, kind, key)
    if alert is None:
        alert = Alert(alert_type=kind, resolved=False, bank_id=connection.bank_id if connection else bank_id,
                      connection_id=connection.connection_id if connection else None,
                      sub_tenant_id=connection.sub_tenant_id if connection else None)
        db.add(alert)
    alert.severity, alert.title, alert.message = severity, title[:500], message
    alert.alert_context = {**(context or {}), "key": key}
    db.flush()


def context_of(db: Session, kind: str, key: str) -> Dict[str, Any]:
    alert = _open(db, kind, key)
    return dict(alert.alert_context or {}) if alert else {}


def close(db: Session, kind: str, key: str, remark: str) -> None:
    """Joins the caller's transaction."""
    alert = _open(db, kind, key)
    if alert is not None:
        alert.resolved, alert.resolved_at, alert.resolution_notes = True, datetime.now(timezone.utc), remark
        db.flush()
