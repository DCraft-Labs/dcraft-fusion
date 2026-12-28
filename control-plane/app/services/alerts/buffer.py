"""Watches Redis, the buffer between capture and the writers. When it is full, capture waits, so every
connection falls behind at once. One alert per customer says so; ``group`` puts the others under it."""
from __future__ import annotations

import logging
import time
from datetime import datetime, timezone
from typing import Dict, Optional, Tuple

import redis
from sqlalchemy.orm import Session

from app.config import settings
from app.models.connection import Connection
from app.models.system import Alert

log = logging.getLogger(__name__)

KIND = "buffer_unavailable"
HELD_S = 300  # a large first load fills it for a moment, which is fine
CLEAR = 0.8  # of the limit: below this the alert ends, so that it does not come and go
SINCE = "fusion:alerts:buffer-full-since"


def judge(used: int, most: int, waits_at: int) -> Optional[str]:
    """``None`` while there is room, else how severe it is. ``waits_at`` is the percentage at which capture waits."""
    if most <= 0 or waits_at <= 0 or used * 100 <= most * waits_at:
        return None
    return "critical" if used * 100 >= most * 95 else "error"


def _look() -> Tuple[Optional[str], str, bool]:
    """``(severity, message, clear)``. Nothing to say and not clear: leave things as they are."""
    waits_at = settings.STREAM_MAX_REDIS_MEM_PCT
    for attempt in range(3):
        try:
            with redis.from_url(settings.REDIS_URL, socket_connect_timeout=3, socket_timeout=5, decode_responses=True) as client:
                info = client.info("memory")
                used, most = int(info.get("used_memory") or 0), int(info.get("maxmemory") or 0)
                level = judge(used, most, waits_at)
                if level is None:
                    client.delete(SINCE)
                    return None, "", judge(int(used / CLEAR), most, waits_at) is None
                client.set(SINCE, int(time.time()), nx=True)
                if time.time() - int(client.get(SINCE) or time.time()) < HELD_S and level != "critical":
                    return None, "", False
                return level, (
                    f"Redis uses {used * 100 // most} % of its memory. Above {waits_at} % capture stops reading, so the changes of "
                    "all connections arrive later. Nothing is lost while the sources keep their logs. Look for a destination that "
                    "does not take its changes, or give Redis more memory."), False
        except (redis.RedisError, ValueError) as exc:
            log.warning("the buffer could not be read: %s", type(exc).__name__)
            if attempt < 2:
                time.sleep(2)
    return "critical", ("Redis does not answer. Capture and the writers need it, so no connection copies anything. "
                        "Changes wait at the sources until it is back."), False


def watch(db: Session) -> None:
    level, message, clear = _look()
    alerts: Dict[tuple, Alert] = {(a.bank_id, a.sub_tenant_id): a for a in db.query(Alert).filter(
        Alert.alert_type == KIND, Alert.resolved.isnot(True))}
    if level is None and not clear:
        return
    if level is not None:
        owners = {tuple(o) for o in db.query(Connection.bank_id, Connection.sub_tenant_id).filter(
            Connection.is_deleted.is_(False), Connection.status == "active").distinct()}
        # An alert without a sub-tenant reaches all of the customer, so the others need none of their own.
        for owner in [o for o in owners if o[1] is None or (o[0], None) not in owners]:
            alert = alerts.get(owner)
            if alert is None:
                alert = Alert(bank_id=owner[0], sub_tenant_id=owner[1], alert_type=KIND, acknowledged=False, resolved=False,
                              triggered_at=datetime.now(timezone.utc), alert_context={})
                db.add(alert)
            alert.severity, alert.message = level, message
            alert.title = "The buffer between capture and the writers is full" if "%" in message else "The buffer does not answer"
    else:
        for alert in alerts.values():
            alert.resolved, alert.resolved_at = True, datetime.now(timezone.utc)
            alert.resolution_notes = "The buffer has room again"
    db.commit()
