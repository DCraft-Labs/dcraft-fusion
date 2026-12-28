"""Alerts of the cost module. Each has a key, so that one problem has one open alert."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Optional
from uuid import UUID

from sqlalchemy import func, or_
from sqlalchemy.orm import Session

from app.models.system import Alert

QUIET = timedelta(hours=24)  # after a person closed the alert of a problem that goes on


def _of(db: Session, bank_id: Optional[UUID], key: str):
    return db.query(Alert).filter(Alert.bank_id.is_(None) if bank_id is None else Alert.bank_id == bank_id,
                                  Alert.alert_context["cost_key"].astext == key)


def raise_alert(db: Session, bank_id: Optional[UUID], key: str, *, kind: str, severity: str, title: str, message: str,
                once: bool = False, context: Optional[Dict[str, Any]] = None) -> None:
    """Open the alert of this key or update the open one, in the caller's transaction. With
    ``once`` a closed one is never opened again: for keys that hold a date."""
    db.execute(func.pg_advisory_xact_lock(func.hashtext(f"cost:{bank_id}:{key}")).select())
    now = datetime.now(timezone.utc)
    alert = _of(db, bank_id, key).filter(Alert.resolved.is_(False)).first()
    if alert is None:
        closed = _of(db, bank_id, key).filter(Alert.alert_context["ended"].astext.is_(None))
        if not once:
            closed = closed.filter(or_(Alert.resolved_at.is_(None), Alert.resolved_at > now - QUIET))
        if closed.first() is not None:
            return
        alert = Alert(bank_id=bank_id, alert_type=kind, triggered_at=now, acknowledged=False, resolved=False)
        db.add(alert)
    alert.severity, alert.title, alert.message = severity, title[:500], message
    alert.alert_context = {**(context or {}), "cost_key": key}
    db.flush()  # sessions here do not flush by themselves


def close_alert(db: Session, bank_id: Optional[UUID], key: str, remark: str) -> None:
    """The problem has ended. If it comes back, it gets a new alert."""
    for alert in _of(db, bank_id, key).filter(Alert.alert_context["ended"].astext.is_(None)):
        if not alert.resolved:
            alert.resolved, alert.resolved_at, alert.resolution_notes = True, datetime.now(timezone.utc), remark
        alert.alert_context = {**alert.alert_context, "ended": "yes"}
    db.flush()
