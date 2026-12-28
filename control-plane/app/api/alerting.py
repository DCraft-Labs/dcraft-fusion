"""Alerts: the list, acknowledging and resolving, and what was sent."""
from datetime import datetime, timezone
from typing import List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from sqlalchemy import and_, func, or_
from sqlalchemy.orm import Session

from app.api import alerting_channels, alerting_escalations, alerting_rules, alerting_suppressions
from app.auth import get_current_user, require_permission
from app.auth.scope import of_customer
from app.database import get_db
from app.models.alerting import AlertHistory, AlertNotificationLog, NotificationChannel
from app.models.auth import User
from app.models.system import Alert
from app.schemas.alert_incidents import Incident
from app.schemas.alerting import (
    AlertAcknowledgeRequest, AlertDelivery, AlertDeliveryListResponse, AlertHistoryListResponse,
    AlertHistoryResponse, AlertListResponse, AlertResolveRequest, AlertResponse,
)
from app.services.alerts import incident

router = APIRouter(prefix="/alerts", tags=["alerts"])
# Before the routes with {alert_id}, which would match these paths too.
for part in (alerting_channels, alerting_escalations, alerting_rules, alerting_suppressions):
    router.include_router(part.router)


def visible(query, user: User):
    """The user's own alerts, and those that belong to the whole customer, such as budgets and evidence."""
    return query.filter(of_customer(Alert, user), or_(
        Alert.sub_tenant_id == user.sub_tenant_id, and_(Alert.sub_tenant_id.is_(None), Alert.connection_id.is_(None))))


def responses(db: Session, rows: List[Alert]) -> List[AlertResponse]:
    counts = dict(db.query(Alert.cause_alert_id, func.count()).filter(
        Alert.cause_alert_id.in_([r.alert_id for r in rows]), Alert.resolved.isnot(True)).group_by(Alert.cause_alert_id).all()) if rows else {}
    return [AlertResponse.model_validate(r).model_copy(update={"explains": counts.get(r.alert_id, 0)}) for r in rows]


def _find(db: Session, alert_id: UUID, user: User) -> Alert:
    alert = visible(db.query(Alert), user).filter(Alert.alert_id == alert_id).first()
    if not alert:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Alert not found")
    return alert


def deliveries(db: Session, condition, limit: int) -> AlertDeliveryListResponse:
    rows = (db.query(AlertNotificationLog, NotificationChannel.channel_name, Alert.title)
            .outerjoin(NotificationChannel, NotificationChannel.channel_id == AlertNotificationLog.channel_id)
            .outerjoin(Alert, Alert.alert_id == AlertNotificationLog.alert_id)
            .filter(condition).order_by(AlertNotificationLog.created_at.desc()).limit(limit))
    return AlertDeliveryListResponse(deliveries=[AlertDelivery(
        log_id=log.log_id, alert_id=log.alert_id, alert_title=title, channel_id=log.channel_id, channel_name=name,
        channel_type=log.channel_type, status=log.status, purpose=log.purpose, retry_count=log.retry_count,
        last_attempt_at=log.sent_at if log.delivery_time_ms is not None else None,
        next_attempt_at=(log.notification_metadata or {}).get("next_attempt_at"),
        error_message=log.error_message) for log, name, title in rows])


@router.get("", response_model=AlertListResponse)
def list_alerts(alert_type: Optional[str] = None, severity: Optional[str] = None,
                status_: Optional[Literal["active", "acknowledged", "resolved"]] = Query(None, alias="status"),
                connection_id: Optional[UUID] = None, search: Optional[str] = None,
                page: int = Query(1, ge=1), page_size: int = Query(50, ge=1, le=100),
                db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    query = visible(db.query(Alert), current_user)
    if alert_type:
        query = query.filter(Alert.alert_type == alert_type)
    if severity:
        query = query.filter(Alert.severity.in_(["error", "high"] if severity == "error" else [severity]))
    if status_ == "resolved":
        query = query.filter(Alert.resolved.is_(True))
    elif status_:
        query = query.filter(Alert.resolved.isnot(True), Alert.acknowledged.is_(True) if status_ == "acknowledged"
                             else Alert.acknowledged.isnot(True))
    if connection_id:
        query = query.filter(Alert.connection_id == connection_id)
    if search:
        query = query.filter(or_(Alert.title.icontains(search, autoescape=True),
                                 Alert.message.icontains(search, autoescape=True)))
    rows = query.order_by(Alert.triggered_at.desc()).offset((page - 1) * page_size).limit(page_size).all()
    return AlertListResponse(alerts=responses(db, rows), total=query.count(),
                             page=page, page_size=page_size)


def _note(db: Session, alert: Alert, new_status: str, user: User, notes: Optional[str], at: datetime) -> None:
    db.add(AlertHistory(alert_id=alert.alert_id, previous_status=alert.status, new_status=new_status,
                        changed_by=user.user_id, changed_at=at, notes=notes))


@router.post("/{alert_id}/acknowledge", response_model=AlertResponse,
             dependencies=[Depends(require_permission("alerts:update"))])
def acknowledge_alert(alert_id: UUID, data: AlertAcknowledgeRequest, db: Session = Depends(get_db),
                      current_user: User = Depends(get_current_user)):
    alert = _find(db, alert_id, current_user)
    if alert.status != "active":
        raise HTTPException(status.HTTP_400_BAD_REQUEST, "Only an active alert can be acknowledged")
    at = datetime.now(timezone.utc)
    _note(db, alert, "acknowledged", current_user, data.notes, at)
    alert.acknowledged, alert.acknowledged_at, alert.acknowledged_by = True, at, current_user.user_id
    db.commit()
    db.refresh(alert)
    return alert


@router.post("/{alert_id}/resolve", response_model=AlertResponse,
             dependencies=[Depends(require_permission("alerts:update"))])
def resolve_alert(alert_id: UUID, data: AlertResolveRequest, db: Session = Depends(get_db),
                  current_user: User = Depends(get_current_user)):
    alert = _find(db, alert_id, current_user)
    if alert.status == "resolved":
        raise HTTPException(status.HTTP_400_BAD_REQUEST, "The alert is already resolved")
    at = datetime.now(timezone.utc)
    _note(db, alert, "resolved", current_user, data.notes, at)
    alert.resolved, alert.resolved_at, alert.resolution_notes = True, at, data.notes
    db.commit()
    db.refresh(alert)
    return alert


@router.get("/{alert_id}/history", response_model=AlertHistoryListResponse)
def get_alert_history(alert_id: UUID, db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    _find(db, alert_id, current_user)
    rows = db.query(AlertHistory).filter(AlertHistory.alert_id == alert_id).order_by(AlertHistory.changed_at.desc())
    return AlertHistoryListResponse(history=[AlertHistoryResponse.model_validate(r) for r in rows.limit(100)])


@router.get("/{alert_id}/deliveries", response_model=AlertDeliveryListResponse)
def list_alert_deliveries(alert_id: UUID, db: Session = Depends(get_db),
                          current_user: User = Depends(get_current_user)):
    """Who was told about this alert, and what is still being tried."""
    _find(db, alert_id, current_user)
    return deliveries(db, AlertNotificationLog.alert_id == alert_id, 100)


@router.get("/{alert_id}/incident", response_model=Incident)
def get_incident(alert_id: UUID, db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    """What explains this alert or what it explains, and what happened when."""
    return incident.of(db, _find(db, alert_id, current_user))


@router.get("/{alert_id}", response_model=AlertResponse)
def get_alert(alert_id: UUID, db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    return responses(db, [_find(db, alert_id, current_user)])[0]
