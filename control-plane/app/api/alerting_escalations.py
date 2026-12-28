"""Who is told when nobody confirms an alert, and the rule for how severe an alert is."""
from datetime import datetime, timezone
from typing import List
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from sqlalchemy.orm import Session

from app.api.alerting_channels import own
from app.auth import get_current_user, require_permission
from app.database import get_db
from app.models.alerting import AlertEscalation, NotificationChannel
from app.models.auth import User
from app.schemas.alert_incidents import EscalationIn, EscalationList, EscalationOut, SeverityKind, SeverityRule
from app.services.alerts import severity

router = APIRouter()
MOST = 20


def _find(db: Session, escalation_id: UUID, user: User) -> AlertEscalation:
    row = own(db.query(AlertEscalation), AlertEscalation, user).filter(AlertEscalation.escalation_id == escalation_id).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Escalation not found")
    return row


def _check_channels(db: Session, ids: List[UUID], user: User) -> List[str]:
    wanted = set(ids)
    found = own(db.query(NotificationChannel), NotificationChannel, user).filter(
        NotificationChannel.channel_id.in_(wanted), NotificationChannel.is_deleted.is_(False)).count()
    if found != len(wanted):
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Notification channel not found")
    return sorted(str(i) for i in wanted)


@router.get("/escalations", response_model=EscalationList)
def list_escalations(db: Session = Depends(get_db), user: User = Depends(get_current_user)):
    rows = own(db.query(AlertEscalation), AlertEscalation, user).order_by(AlertEscalation.after_minutes, AlertEscalation.escalation_name).all()
    return EscalationList(escalations=[EscalationOut.model_validate(r) for r in rows])


@router.post("/escalations", response_model=EscalationOut, status_code=status.HTTP_201_CREATED,
             dependencies=[Depends(require_permission("alerts:create"))])
def create_escalation(data: EscalationIn, db: Session = Depends(get_db), user: User = Depends(get_current_user)):
    if own(db.query(AlertEscalation), AlertEscalation, user).count() >= MOST:
        raise HTTPException(status.HTTP_400_BAD_REQUEST, f"There can be {MOST} escalations at most.")
    row = AlertEscalation(bank_id=user.bank_id, sub_tenant_id=user.sub_tenant_id, created_by=user.user_id,
                          active_since=datetime.now(timezone.utc),
                          **{**data.model_dump(), "channel_ids": _check_channels(db, data.channel_ids, user)})
    db.add(row)
    db.commit()
    db.refresh(row)
    return row


@router.put("/escalations/{escalation_id}", response_model=EscalationOut,
            dependencies=[Depends(require_permission("alerts:update"))])
def change_escalation(escalation_id: UUID, data: EscalationIn, db: Session = Depends(get_db), user: User = Depends(get_current_user)):
    row = _find(db, escalation_id, user)
    if data.is_active and not row.is_active:  # not for alerts that were raised while it was off
        row.active_since = datetime.now(timezone.utc)
    for name, value in {**data.model_dump(), "channel_ids": _check_channels(db, data.channel_ids, user)}.items():
        setattr(row, name, value)
    row.updated_by = user.user_id
    db.commit()
    db.refresh(row)
    return row


@router.delete("/escalations/{escalation_id}", status_code=status.HTTP_204_NO_CONTENT,
               dependencies=[Depends(require_permission("alerts:delete"))])
def delete_escalation(escalation_id: UUID, db: Session = Depends(get_db), user: User = Depends(get_current_user)):
    db.delete(_find(db, escalation_id, user))
    db.commit()


@router.get("/severities", response_model=SeverityRule, dependencies=[Depends(get_current_user)])
def severity_rule():
    return SeverityRule(levels=[{"level": name, "meaning": meaning} for name, meaning in severity.LEVELS.items()],
                        kinds=[SeverityKind(alert_type=t, label=k.label, level=k.level, why=k.why) for t, k in severity.KINDS.items()])
