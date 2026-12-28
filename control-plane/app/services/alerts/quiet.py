"""Suppressions: alerts are still recorded, but nobody is told while one applies."""
from __future__ import annotations

from datetime import datetime, time, timedelta, timezone
from typing import Any, Dict, List, Optional
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from sqlalchemy.orm import Session

from app.models.alerting import AlertSuppression
from app.models.system import Alert

DAYS = ("Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun")


def _clock(value: str) -> time:
    hours, minutes = value.split(":")[:2]
    return time(int(hours), int(minutes))


def pattern_problem(pattern: Optional[Dict[str, Any]]) -> Optional[str]:
    """Why a weekly pattern cannot be used, or None."""
    if not pattern:
        return "A repeating suppression needs its days and times."
    if not pattern.get("days") or any(d not in DAYS for d in pattern["days"]):
        return f"days must be some of: {', '.join(DAYS)}"
    try:
        if _clock(pattern["start_time"]) == _clock(pattern["end_time"]):
            return "The daily start and end must differ."
        ZoneInfo(pattern.get("timezone") or "UTC")
    except (KeyError, ValueError, AttributeError, TypeError, ZoneInfoNotFoundError):
        return "The daily start, end or time zone is not valid."
    return None


def in_pattern(pattern: Dict[str, Any], at: datetime) -> bool:
    """A window that ends before it starts runs past midnight and belongs to the day it started on."""
    if pattern_problem(pattern):
        return False
    local = at.astimezone(ZoneInfo(pattern.get("timezone") or "UTC"))
    start, end, clock = _clock(pattern["start_time"]), _clock(pattern["end_time"]), local.time()
    today = DAYS[local.weekday()] in pattern["days"]
    yesterday = DAYS[(local - timedelta(days=1)).weekday()] in pattern["days"]
    if start < end:
        return today and start <= clock < end
    return (today and clock >= start) or (yesterday and clock < end)


def _covers(row: AlertSuppression, alert: Alert) -> bool:
    if row.scope_type == "all":
        return True
    if row.scope_type == "connection":
        return alert.connection_id in (row.connection_ids or [])
    rule_id = (alert.alert_context or {}).get("rule_id")
    return rule_id is not None and rule_id in {str(r) for r in row.rule_ids or []}


def active(db: Session, at: Optional[datetime] = None) -> List[AlertSuppression]:
    at = at or datetime.now(timezone.utc)
    rows = db.query(AlertSuppression).filter(
        AlertSuppression.is_active.is_(True), AlertSuppression.start_time <= at, AlertSuppression.end_time > at)
    return [r for r in rows if not r.is_recurring or in_pattern(r.recurrence_pattern or {}, at)]


def is_quiet(rows: List[AlertSuppression], alert: Alert) -> bool:
    return any(r.bank_id == alert.bank_id and r.sub_tenant_id == alert.sub_tenant_id and _covers(r, alert)
               for r in rows)
