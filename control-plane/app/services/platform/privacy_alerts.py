"""Alerts of the privacy module, through the channels the customer has set up."""
from __future__ import annotations

from typing import Any, Dict, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.alerting import NotificationChannel
from app.models.system import Alert

ANY = object()


def tell(db: Session, *, bank_id: Optional[UUID], kind: str, title: str, message: str, context: Dict[str, Any],
         sub_tenant_id: Any = ANY, severity: str = "high") -> None:
    """A channel only gets alerts of its own sub-tenant. What concerns the whole customer (``ANY``)
    therefore becomes one alert for every sub-tenant that has a channel."""
    subs = [sub_tenant_id]
    if sub_tenant_id is ANY:
        subs = [s for (s,) in db.query(NotificationChannel.sub_tenant_id).filter(
            NotificationChannel.bank_id == bank_id, NotificationChannel.is_active.is_(True),
            NotificationChannel.is_deleted.is_(False)).distinct()] or [None]
    for sub in subs:
        db.add(Alert(bank_id=bank_id, sub_tenant_id=sub, alert_type=kind, severity=severity, title=title, message=message,
                     alert_context=context))
