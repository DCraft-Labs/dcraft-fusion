"""What happened with an alert, in order. Everything is read from what was recorded at the time."""
from __future__ import annotations

from typing import List

from sqlalchemy.orm import Session

from app.models.alerting import AlertHistory, AlertNotificationLog, NotificationChannel
from app.models.system import Alert
from app.schemas.alert_incidents import Incident, Related, TimelineEntry

MOST = 100


def _related(alert: Alert) -> Related:
    return Related.model_validate(alert)


def _messages(db: Session, alert: Alert) -> List[TimelineEntry]:
    rows = (db.query(AlertNotificationLog, NotificationChannel.channel_name)
            .outerjoin(NotificationChannel, NotificationChannel.channel_id == AlertNotificationLog.channel_id)
            .filter(AlertNotificationLog.alert_id == alert.alert_id, AlertNotificationLog.status.in_(("sent", "failed")))
            .order_by(AlertNotificationLog.sent_at.desc()).limit(MOST))
    out = []
    for log, name in rows:
        to = name or f"a deleted {log.channel_type} channel"
        if log.status == "failed":
            out.append(TimelineEntry(at=log.sent_at, kind="not_sent", text=f"Could not be sent to {to}", detail=log.error_message))
        elif log.purpose == "escalated":
            out.append(TimelineEntry(at=log.sent_at, kind="escalated", text=f"Nobody had confirmed it, so {to} was told"))
        elif log.purpose in ("confirmed", "resolved"):
            out.append(TimelineEntry(at=log.sent_at, kind="sent", text=f"{to} was told that it is {log.purpose}"))
        else:
            out.append(TimelineEntry(at=log.sent_at, kind="sent", text=f"Sent to {to}"))
    return out


def _states(db: Session, alert: Alert) -> List[TimelineEntry]:
    out, resolved = [], False
    for row in db.query(AlertHistory).filter(AlertHistory.alert_id == alert.alert_id).order_by(AlertHistory.changed_at.desc()).limit(MOST):
        if row.new_status == row.previous_status:
            out.append(TimelineEntry(at=row.changed_at, kind="note", text=row.notes or "Changed", who=row.changed_by))
        elif row.new_status == "acknowledged":
            out.append(TimelineEntry(at=row.changed_at, kind="confirmed", text="Confirmed", detail=row.notes, who=row.changed_by))
        else:
            resolved = True
            out.append(TimelineEntry(at=row.changed_at, kind="resolved", text="Resolved", detail=row.notes, who=row.changed_by))
    if alert.resolved and not resolved and alert.resolved_at:  # the modules end their own alerts without an entry
        out.append(TimelineEntry(at=alert.resolved_at, kind="resolved", text="Ended by itself", detail=alert.resolution_notes))
    return out


def of(db: Session, alert: Alert) -> Incident:
    effects = db.query(Alert).filter(Alert.cause_alert_id == alert.alert_id).order_by(Alert.triggered_at).limit(MOST).all()
    timeline = [TimelineEntry(at=alert.triggered_at, kind="raised", text="Raised")] + _states(db, alert) + _messages(db, alert)
    for effect in effects:
        timeline.append(TimelineEntry(at=effect.triggered_at, kind="joined", text=f"Also: {effect.title}", alert_id=effect.alert_id))
    cause = db.get(Alert, alert.cause_alert_id) if alert.cause_alert_id else None
    return Incident(cause=_related(cause) if cause else None, effects=[_related(e) for e in effects],
                    timeline=sorted(timeline, key=lambda e: e.at))
