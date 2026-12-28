"""Suppressions: periods in which alerts are recorded but nobody is told."""
from datetime import datetime, timezone
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from sqlalchemy.orm import Session

from app.api.alerting_channels import own
from app.auth import get_current_user, require_permission
from app.database import get_db
from app.models.alerting import AlertRule, AlertSuppression
from app.models.auth import User
from app.models.connection import Connection
from app.schemas.alerting import (
    AlertSuppressionCreate, AlertSuppressionListResponse, AlertSuppressionResponse, AlertSuppressionUpdate,
)

router = APIRouter()


def _find(db: Session, suppression_id: UUID, user: User) -> AlertSuppression:
    row = own(db.query(AlertSuppression), AlertSuppression, user).filter(
        AlertSuppression.suppression_id == suppression_id).first()
    if not row:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Suppression not found")
    return row


def _utc(value: datetime) -> datetime:
    return value if value.tzinfo else value.replace(tzinfo=timezone.utc)


@router.post("/suppressions", response_model=AlertSuppressionResponse, status_code=status.HTTP_201_CREATED,
             dependencies=[Depends(require_permission("alerts:create"))])
def create_alert_suppression(data: AlertSuppressionCreate, db: Session = Depends(get_db),
                             current_user: User = Depends(get_current_user)):
    for rule_id in data.rule_ids or []:
        if not own(db.query(AlertRule), AlertRule, current_user).filter(AlertRule.rule_id == rule_id).first():
            raise HTTPException(status.HTTP_404_NOT_FOUND, "Alert rule not found")
    for connection_id in data.connection_ids or []:
        if not own(db.query(Connection), Connection, current_user).filter(
                Connection.connection_id == connection_id).first():
            raise HTTPException(status.HTTP_404_NOT_FOUND, "Connection not found")
    row = AlertSuppression(bank_id=current_user.bank_id, sub_tenant_id=current_user.sub_tenant_id,
                           created_by=current_user.user_id, **data.model_dump())
    row.start_time, row.end_time = _utc(data.start_time), _utc(data.end_time)
    db.add(row)
    db.commit()
    db.refresh(row)
    return row


@router.get("/suppressions", response_model=AlertSuppressionListResponse)
def list_alert_suppressions(page: int = Query(1, ge=1), page_size: int = Query(50, ge=1, le=100),
                            db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    query = own(db.query(AlertSuppression), AlertSuppression, current_user)
    rows = query.order_by(AlertSuppression.created_at.desc()).offset((page - 1) * page_size).limit(page_size).all()
    return AlertSuppressionListResponse(suppressions=[AlertSuppressionResponse.model_validate(r) for r in rows],
                                        total=query.count(), page=page, page_size=page_size)


@router.patch("/suppressions/{suppression_id}", response_model=AlertSuppressionResponse,
              dependencies=[Depends(require_permission("alerts:update"))])
def update_alert_suppression(suppression_id: UUID, data: AlertSuppressionUpdate, db: Session = Depends(get_db),
                             current_user: User = Depends(get_current_user)):
    row = _find(db, suppression_id, current_user)
    if data.end_time is not None and _utc(data.end_time) <= _utc(row.start_time):
        raise HTTPException(status.HTTP_400_BAD_REQUEST, "end_time must be after start_time")
    for field, value in data.model_dump(exclude_unset=True).items():
        if value is not None or field == "description":
            setattr(row, field, _utc(value) if field == "end_time" else value)
    row.updated_by = current_user.user_id
    db.commit()
    db.refresh(row)
    return row


@router.delete("/suppressions/{suppression_id}", status_code=status.HTTP_204_NO_CONTENT,
               dependencies=[Depends(require_permission("alerts:delete"))])
def delete_alert_suppression(suppression_id: UUID, db: Session = Depends(get_db),
                             current_user: User = Depends(get_current_user)):
    db.delete(_find(db, suppression_id, current_user))
    db.commit()
