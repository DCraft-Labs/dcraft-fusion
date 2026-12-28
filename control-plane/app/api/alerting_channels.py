"""Notification channels: where alerts are sent."""
from datetime import datetime, timezone
from typing import Optional
from uuid import UUID, uuid4

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import ValidationError
from sqlalchemy.orm import Session

from app.auth import get_current_user, require_permission
from app.auth.scope import of_part
from app.database import get_db
from app.models.alerting import AlertRule, AlertRuleChannel, NotificationChannel
from app.models.auth import User
from app.schemas.alerting import (
    AlertDeliveryListResponse, NotificationChannelCreate, NotificationChannelListResponse,
    NotificationChannelResponse, NotificationChannelTestResponse, NotificationChannelUpdate, check_channel_config,
)
from app.services.alerts import channels as service

router = APIRouter()


def own(query, model, user: User):
    """Only rows of the user's own customer and part."""
    return query.filter(of_part(model, user))


def _find(db: Session, channel_id: UUID, user: User) -> NotificationChannel:
    channel = own(db.query(NotificationChannel), NotificationChannel, user).filter(
        NotificationChannel.channel_id == channel_id, NotificationChannel.is_deleted.is_(False)).first()
    if not channel:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Notification channel not found")
    return channel


def _check_name(db: Session, name: str, user: User, but: Optional[UUID] = None) -> None:
    same = own(db.query(NotificationChannel), NotificationChannel, user).filter(
        NotificationChannel.channel_name == name, NotificationChannel.is_deleted.is_(False))
    if but:
        same = same.filter(NotificationChannel.channel_id != but)
    if same.first():
        raise HTTPException(status.HTTP_400_BAD_REQUEST, f"A channel named '{name}' already exists")


@router.post("/channels", response_model=NotificationChannelResponse, status_code=status.HTTP_201_CREATED,
             dependencies=[Depends(require_permission("alerts:create"))])
def create_notification_channel(data: NotificationChannelCreate, db: Session = Depends(get_db),
                                current_user: User = Depends(get_current_user)):
    _check_name(db, data.channel_name, current_user)
    channel = NotificationChannel(
        bank_id=current_user.bank_id, sub_tenant_id=current_user.sub_tenant_id, created_by=current_user.user_id,
        config=service.store(data.channel_type, data.config), **data.model_dump(exclude={"config"}))
    db.add(channel)
    db.commit()
    db.refresh(channel)
    return channel


@router.get("/channels", response_model=NotificationChannelListResponse)
def list_notification_channels(page: int = Query(1, ge=1), page_size: int = Query(50, ge=1, le=100),
                               db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    query = own(db.query(NotificationChannel), NotificationChannel, current_user).filter(
        NotificationChannel.is_deleted.is_(False))
    rows = query.order_by(NotificationChannel.created_at.desc()).offset((page - 1) * page_size).limit(page_size).all()
    return NotificationChannelListResponse(
        channels=[NotificationChannelResponse.model_validate(r) for r in rows], total=query.count(),
        page=page, page_size=page_size, email_ready=service.email_ready())


@router.get("/channels/{channel_id}", response_model=NotificationChannelResponse)
def get_notification_channel(channel_id: UUID, db: Session = Depends(get_db),
                             current_user: User = Depends(get_current_user)):
    return _find(db, channel_id, current_user)


@router.get("/channels/{channel_id}/deliveries", response_model=AlertDeliveryListResponse)
def list_channel_deliveries(channel_id: UUID, limit: int = Query(20, ge=1, le=100), db: Session = Depends(get_db),
                            current_user: User = Depends(get_current_user)):
    """The latest messages of this channel, with what went wrong."""
    from app.api.alerting import deliveries
    from app.models.alerting import AlertNotificationLog
    _find(db, channel_id, current_user)
    return deliveries(db, AlertNotificationLog.channel_id == channel_id, limit)


@router.patch("/channels/{channel_id}", response_model=NotificationChannelResponse,
              dependencies=[Depends(require_permission("alerts:update"))])
def update_notification_channel(channel_id: UUID, data: NotificationChannelUpdate, db: Session = Depends(get_db),
                                current_user: User = Depends(get_current_user)):
    channel = _find(db, channel_id, current_user)
    changes = data.model_dump(exclude_unset=True)
    if changes.get("channel_name"):
        _check_name(db, changes["channel_name"], current_user, but=channel_id)
    if changes.get("config") is not None:
        try:
            checked = check_channel_config(channel.channel_type, changes["config"])
        except ValidationError:
            raise HTTPException(status.HTTP_400_BAD_REQUEST, "One of the email addresses is not valid.")
        except ValueError as exc:
            raise HTTPException(status.HTTP_400_BAD_REQUEST, str(exc))
        changes["config"] = service.store(channel.channel_type, checked)
        channel.is_verified, channel.verified_at = False, None
    for field, value in changes.items():
        if value is not None or field in ("description", "rate_limit_per_hour", "rate_limit_per_day"):
            setattr(channel, field, value)
    channel.updated_by = current_user.user_id
    db.commit()
    db.refresh(channel)
    return channel


@router.delete("/channels/{channel_id}", status_code=status.HTTP_204_NO_CONTENT,
               dependencies=[Depends(require_permission("alerts:delete"))])
def delete_notification_channel(channel_id: UUID,
                                force: bool = Query(False, description="Also when alert rules use it"),
                                db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    channel = _find(db, channel_id, current_user)
    used = db.query(AlertRuleChannel).join(AlertRule, AlertRule.rule_id == AlertRuleChannel.rule_id).filter(
        AlertRuleChannel.channel_id == channel_id, AlertRule.is_deleted.is_(False)).count()
    if used and not force:
        raise HTTPException(status.HTTP_400_BAD_REQUEST,
                            f"{used} alert rule(s) use this channel. Use force=true to delete it anyway.")
    channel.is_deleted, channel.is_active, channel.updated_by = True, False, current_user.user_id
    db.commit()


@router.post("/channels/{channel_id}/test", response_model=NotificationChannelTestResponse,
             dependencies=[Depends(require_permission("alerts:create"))])
def test_notification_channel(channel_id: UUID, db: Session = Depends(get_db),
                              current_user: User = Depends(get_current_user)):
    """Send a real message through the channel, the same way an alert is sent."""
    channel = _find(db, channel_id, current_user)
    at = datetime.now(timezone.utc)
    result = service.send(channel.channel_type, dict(channel.config or {}), {
        "event": "test", "alert_id": f"test-{uuid4()}", "severity": "info", "title": f"Test message from Fusion to {channel.channel_name}",
        "message": "Alerts will arrive here. Nothing is wrong.", "triggered_at": at.isoformat(),
    })
    channel.last_test_at, channel.last_test_status = at, "sent" if result.ok else "failed"
    channel.last_test_error = result.error
    if result.ok:
        channel.is_verified, channel.verified_at = True, at
    db.commit()
    return NotificationChannelTestResponse(
        success=result.ok, message=result.error or "The message was accepted.",
        delivery_time_ms=result.took_ms, tested_at=at)
