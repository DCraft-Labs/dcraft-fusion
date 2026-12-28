"""Delivers every open alert, whoever raised it, and tries again when a delivery fails.

An alert of a rule goes to the channels of that rule. An alert the engine raised itself (reading
stopped, changes set aside, an erased person returned) goes to all active channels of the customer.
An alert that another one explains (``group``) is not sent: it is named in the message of its cause.
"""
from __future__ import annotations

import logging
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func, or_
from sqlalchemy.orm import Session, aliased

from app.config import settings
from app.models.alerting import AlertNotificationLog, AlertRule, AlertRuleChannel, NotificationChannel
from app.models.connection import Connection
from app.models.system import Alert
from app.services.alerts import channels, quiet
from app.services.alerts.formats import MOST_EFFECTS
from app.services.alerts.severity import known

log = logging.getLogger(__name__)

RETRY_AFTER = [timedelta(seconds=30), timedelta(minutes=2), timedelta(minutes=10), timedelta(minutes=30),
               timedelta(hours=2)]
# An alert that is older when a channel could first take it is not sent any more.
LOOK_BACK = timedelta(days=7)
# How long after a message an incident at PagerDuty is still closed from here.
ANSWER_FOR = timedelta(days=30)
EXPLAINED = "Another alert explains this one, and that one is sent."
PER_ROUND = 100
PARALLEL = 5


def now() -> datetime:
    return datetime.now(timezone.utc)


def _rule_id(alert: Alert) -> Optional[UUID]:
    try:
        return UUID(str((alert.alert_context or {})["rule_id"]))
    except (KeyError, ValueError):
        return None


def for_everybody(alert: Alert) -> bool:
    """Budgets, evidence and the like belong to the whole customer, not to one of its sub-tenants."""
    return alert.sub_tenant_id is None and alert.connection_id is None


def concerns(alert: Alert, bank_id: Optional[UUID], sub_tenant_id: Optional[UUID]) -> bool:
    return alert.bank_id == bank_id and (for_everybody(alert) or alert.sub_tenant_id == sub_tenant_id)


def channels_for(db: Session, alert: Alert) -> List[NotificationChannel]:
    query = db.query(NotificationChannel).filter(
        NotificationChannel.bank_id == alert.bank_id,
        NotificationChannel.is_active.is_(True), NotificationChannel.is_deleted.is_(False),
        NotificationChannel.created_at <= alert.triggered_at)
    if not for_everybody(alert):
        query = query.filter(NotificationChannel.sub_tenant_id == alert.sub_tenant_id)
    rule_id = _rule_id(alert)
    if rule_id is not None and not db.query(AlertRule.all_channels).filter(AlertRule.rule_id == rule_id).scalar():
        query = query.join(AlertRuleChannel, AlertRuleChannel.channel_id == NotificationChannel.channel_id).filter(
            AlertRuleChannel.rule_id == rule_id)
    return query.all()


def note_of(db: Session, alert: Alert) -> Dict[str, Any]:
    """What is sent. Only named fields: the context of an alert can hold details that must stay here."""
    conn = db.get(Connection, alert.connection_id) if alert.connection_id else None
    context = alert.alert_context or {}
    note = {
        "event": "alert", "alert_id": str(alert.alert_id), "alert_type": alert.alert_type,
        "severity": known(alert.severity), "title": alert.title, "message": alert.message,
        "triggered_at": alert.triggered_at.isoformat(),
        "connection_id": str(alert.connection_id) if alert.connection_id else None,
        "connection_name": conn.connection_name if conn else None, "rule_name": context.get("rule_name"),
    }
    effects = db.query(Alert.title).filter(Alert.cause_alert_id == alert.alert_id, Alert.resolved.isnot(True))
    titles = [t for (t,) in effects.order_by(Alert.triggered_at).limit(MOST_EFFECTS)]
    if titles:
        note["effects"], note["effects_total"] = titles, effects.count()
    if settings.CONSOLE_URL:
        note["url"] = f"{settings.CONSOLE_URL.rstrip('/')}/alerts/{alert.alert_id}"
    return note


def add(db: Session, alert: Alert, channel: NotificationChannel, note: Dict[str, Any], at: datetime, **more: Any) -> None:
    db.add(AlertNotificationLog(
        alert_id=alert.alert_id, channel_id=channel.channel_id, channel_type=channel.channel_type, status="waiting",
        sent_at=at, retry_count=0, notification_content=note, notification_metadata={"next_attempt_at": at.isoformat()}, **more))


def queue_new(db: Session) -> None:
    """Prepare a delivery for every open alert and channel that has none yet."""
    at = now()
    suppressions = quiet.active(db, at)
    alerts = db.query(Alert).filter(Alert.resolved.isnot(True), Alert.cause_alert_id.is_(None),
                                    Alert.triggered_at > at - LOOK_BACK).all()
    if not alerts:
        return
    done = set(db.query(AlertNotificationLog.alert_id, AlertNotificationLog.channel_id).filter(
        AlertNotificationLog.alert_id.in_([a.alert_id for a in alerts]), AlertNotificationLog.purpose == "raised",
        AlertNotificationLog.error_message.is_distinct_from(EXPLAINED)))
    known_rules = {r for (r,) in db.query(AlertRule.rule_id)}
    for alert in alerts:
        if quiet.is_quiet(suppressions, alert):
            continue
        missing = [c for c in channels_for(db, alert) if (alert.alert_id, c.channel_id) not in done]
        if not missing:
            continue
        note, rule_id = note_of(db, alert), _rule_id(alert)
        for channel in missing:
            add(db, alert, channel, note, at, rule_id=rule_id if rule_id in known_rules else None)
    db.commit()


def queue_answers(db: Session) -> None:
    """PagerDuty keeps an incident open and calls people until it is told that somebody confirmed or resolved it."""
    at, told, later = now(), AlertNotificationLog, aliased(AlertNotificationLog)
    for purpose, state in (("confirmed", Alert.acknowledged.is_(True) & Alert.resolved.isnot(True)), ("resolved", Alert.resolved.is_(True))):
        rows = (db.query(Alert, NotificationChannel).join(told, told.alert_id == Alert.alert_id)
                .join(NotificationChannel, NotificationChannel.channel_id == told.channel_id)
                .filter(told.channel_type == "pagerduty", told.status == "sent", told.purpose.in_(("raised", "escalated")),
                        told.sent_at > at - ANSWER_FOR, NotificationChannel.is_deleted.is_(False), state,
                        ~db.query(later).filter(later.alert_id == Alert.alert_id, later.channel_id == told.channel_id,
                                                later.purpose == purpose).exists()).distinct().all())
        for alert, channel in rows:
            add(db, alert, channel, {**note_of(db, alert), "purpose": purpose}, at, purpose=purpose)
    db.commit()


def _room(db: Session, channel: NotificationChannel, at: datetime) -> int:
    """How many messages the limits of the channel still allow."""
    room = PER_ROUND
    for limit, span in ((channel.rate_limit_per_hour, timedelta(hours=1)),
                        (channel.rate_limit_per_day, timedelta(days=1))):
        if limit:
            sent = db.query(func.count(AlertNotificationLog.log_id)).filter(
                AlertNotificationLog.channel_id == channel.channel_id, AlertNotificationLog.status == "sent",
                AlertNotificationLog.sent_at > at - span).scalar() or 0
            room = min(room, limit - sent)
    return max(0, room)


def _due(db: Session, at: datetime) -> List[AlertNotificationLog]:
    waiting = db.query(AlertNotificationLog).filter(AlertNotificationLog.status == "waiting").order_by(
        AlertNotificationLog.created_at).limit(PER_ROUND * 10).all()
    return [w for w in waiting
            if datetime.fromisoformat(w.notification_metadata.get("next_attempt_at") or at.isoformat()) <= at]


def _close(row: AlertNotificationLog, status: str, error: str) -> None:
    row.status, row.error_message, row.notification_metadata = status, error, {}


def _record(db: Session, row: AlertNotificationLog, result: channels.Result) -> None:
    at = now()
    row.sent_at, row.delivery_time_ms = at, result.took_ms
    row.response_code, row.error_message = result.code, result.error
    if result.ok:
        row.status, row.notification_metadata = "sent", {}
        alert = db.get(Alert, row.alert_id)
        if alert is not None and not alert.webhook_sent:
            alert.webhook_sent, alert.webhook_sent_at = True, at
        return
    if result.retry and row.retry_count < len(RETRY_AFTER):
        row.notification_metadata = {"next_attempt_at": (at + RETRY_AFTER[row.retry_count]).isoformat()}
        row.retry_count += 1
        return
    _close(row, "failed", result.error or "The delivery failed.")
    log.error("Alert %s could not be delivered to channel %s", row.alert_id, row.channel_id)


def send_due(db: Session) -> None:
    at = now()
    suppressions, room, batch = quiet.active(db, at), {}, []
    for row in _due(db, at):
        channel, alert = db.get(NotificationChannel, row.channel_id) if row.channel_id else None, db.get(Alert, row.alert_id)
        if channel is None or channel.is_deleted or not channel.is_active:
            _close(row, "skipped", "The channel was removed or switched off.")
        elif row.purpose in ("confirmed", "resolved"):
            if alert is None or (row.purpose == "confirmed" and alert.resolved):
                _close(row, "skipped", "The alert was resolved in the meantime.")
            elif len(batch) < PER_ROUND:  # no limit and no suppression holds this back, or the incident would stay open
                batch.append((row, channel.channel_type, dict(channel.config or {}), dict(row.notification_content)))
        elif row.purpose == "escalated" and alert is not None and alert.acknowledged and not alert.resolved:
            _close(row, "skipped", "Somebody confirmed the alert before.")
        elif alert is not None and alert.cause_alert_id is not None and not alert.resolved:
            _close(row, "skipped", EXPLAINED)
        elif alert is None or alert.resolved:
            _close(row, "skipped", "The alert was resolved before it could be delivered.")
        elif quiet.is_quiet(suppressions, alert):
            continue
        else:
            room.setdefault(channel.channel_id, _room(db, channel, at))
            if room[channel.channel_id] <= 0:
                row.error_message = "Waiting: the channel has reached its limit."
                continue
            if len(batch) < PER_ROUND:
                room[channel.channel_id] -= 1
                batch.append((row, channel.channel_type, dict(channel.config or {}), dict(row.notification_content)))
    db.commit()
    if not batch:
        return
    with ThreadPoolExecutor(PARALLEL, thread_name_prefix="alert-send") as pool:
        results = [(row, pool.submit(channels.send, kind, config, note)) for row, kind, config, note in batch]
        for row, pending in results:
            _record(db, row, pending.result())
            db.commit()
