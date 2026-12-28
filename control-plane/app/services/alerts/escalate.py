"""Tells more people when nobody has confirmed an alert after some time."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.alerting import AlertEscalation, AlertNotificationLog, NotificationChannel
from app.models.system import Alert
from app.services.alerts import deliver, quiet
from app.services.alerts.severity import RANK, known

Last = Dict[Tuple[UUID, UUID, UUID], AlertNotificationLog]


def next_round(step: AlertEscalation, alert: Alert, last: Optional[AlertNotificationLog], now: datetime) -> Optional[int]:
    """The number of the message that is due now for one channel, or None."""
    if alert.resolved or alert.acknowledged or alert.cause_alert_id is not None or alert.triggered_at < step.active_since:
        return None
    if RANK[known(alert.severity)] > RANK[known(step.min_severity)]:
        return None
    if last is None:
        return 1 if now - alert.triggered_at >= timedelta(minutes=step.after_minutes) else None
    if not step.repeat_minutes or last.status == "waiting":
        return None
    return last.round + 1 if now - last.created_at >= timedelta(minutes=step.repeat_minutes) else None


def _channels(db: Session, step: AlertEscalation) -> List[NotificationChannel]:
    return db.query(NotificationChannel).filter(
        NotificationChannel.channel_id.in_([UUID(c) for c in step.channel_ids]), NotificationChannel.bank_id == step.bank_id,
        NotificationChannel.sub_tenant_id == step.sub_tenant_id, NotificationChannel.is_active.is_(True),
        NotificationChannel.is_deleted.is_(False)).all()


def _span(minutes: int) -> str:
    size, name = (minutes // 60, "hour") if minutes >= 60 and minutes % 60 == 0 else (minutes, "minute")
    return f"{size} {name}{'s' * (size != 1)}"


def run(db: Session) -> None:
    now = datetime.now(timezone.utc)
    steps = db.query(AlertEscalation).filter(AlertEscalation.is_active.is_(True)).all()
    if not steps:
        return
    alerts = db.query(Alert).filter(Alert.resolved.isnot(True), Alert.acknowledged.isnot(True), Alert.cause_alert_id.is_(None),
                                    Alert.triggered_at > now - deliver.LOOK_BACK).all()
    last: Last = {}
    for row in db.query(AlertNotificationLog).filter(
            AlertNotificationLog.escalation_id.isnot(None),
            AlertNotificationLog.alert_id.in_([a.alert_id for a in alerts])).order_by(AlertNotificationLog.round):
        last[(row.escalation_id, row.alert_id, row.channel_id)] = row
    suppressions = quiet.active(db, now)
    for step in steps:
        channels = _channels(db, step)
        for alert in alerts:
            if not deliver.concerns(alert, step.bank_id, step.sub_tenant_id) or quiet.is_quiet(suppressions, alert):
                continue
            for channel in channels:
                number = next_round(step, alert, last.get((step.escalation_id, alert.alert_id, channel.channel_id)), now)
                if number is None:
                    continue
                waited = int((now - alert.triggered_at).total_seconds() // 60)
                note = {**deliver.note_of(db, alert), "purpose": "escalated",
                        "escalation": f"Nobody has confirmed this alert for {_span(waited)}."}
                deliver.add(db, alert, channel, note, now, purpose="escalated", escalation_id=step.escalation_id, round=number)
    db.commit()
