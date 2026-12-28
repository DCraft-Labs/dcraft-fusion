"""Alert rules: when an alert is raised, and who is told."""
from typing import Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from sqlalchemy.orm import Session

from app.api.alerting_channels import own
from app.auth import get_current_user, require_permission
from app.database import get_db
from app.models.alerting import AlertEvaluation, AlertRule, AlertRuleChannel, NotificationChannel
from app.models.auth import User
from app.models.connection import Connection
from app.models.source_destination import Destination, Source
from app.schemas.alerting import (
    AlertEvaluationListResponse, AlertEvaluationResponse, AlertRuleCreate, AlertRuleListResponse, AlertRuleResponse,
    AlertRuleTestRequest, AlertRuleTestResponse, AlertRuleUpdate, RuleScope, RuleTestValue,
)
from app.services.alerts import rules as service

router = APIRouter()

CHECK_EVERY_MINUTES = 1


def _find(db: Session, rule_id: UUID, user: User) -> AlertRule:
    rule = own(db.query(AlertRule), AlertRule, user).filter(
        AlertRule.rule_id == rule_id, AlertRule.is_deleted.is_(False)).first()
    if not rule:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Alert rule not found")
    return rule


def _check_scope(db: Session, scope: RuleScope, user: User) -> None:
    for model, kind in ((Connection, "connection"), (Source, "source"), (Destination, "destination")):
        wanted = getattr(scope, f"{kind}_id")
        if wanted and not own(db.query(model), model, user).filter(getattr(model, f"{kind}_id") == wanted).first():
            raise HTTPException(status.HTTP_404_NOT_FOUND, f"{kind.capitalize()} not found")


def _check_name(db: Session, name: str, user: User, but: Optional[UUID] = None) -> None:
    same = own(db.query(AlertRule), AlertRule, user).filter(
        AlertRule.rule_name == name, AlertRule.is_deleted.is_(False))
    if but:
        same = same.filter(AlertRule.rule_id != but)
    if same.first():
        raise HTTPException(status.HTTP_400_BAD_REQUEST, f"A rule named '{name}' already exists")


def _set_channels(db: Session, rule_id: UUID, channel_ids: List[UUID], user: User) -> None:
    wanted = set(channel_ids)
    found = own(db.query(NotificationChannel), NotificationChannel, user).filter(
        NotificationChannel.channel_id.in_(wanted), NotificationChannel.is_deleted.is_(False)).count()
    if found != len(wanted):
        raise HTTPException(status.HTTP_404_NOT_FOUND, "Notification channel not found")
    db.query(AlertRuleChannel).filter(AlertRuleChannel.rule_id == rule_id).delete(synchronize_session=False)
    db.add_all([AlertRuleChannel(rule_id=rule_id, channel_id=c) for c in wanted])


def _responses(db: Session, rows: List[AlertRule]) -> List[AlertRuleResponse]:
    attached: Dict[UUID, List[UUID]] = {}
    links = db.query(AlertRuleChannel.rule_id, AlertRuleChannel.channel_id).join(
        NotificationChannel, NotificationChannel.channel_id == AlertRuleChannel.channel_id).filter(
        AlertRuleChannel.rule_id.in_([r.rule_id for r in rows]), NotificationChannel.is_deleted.is_(False))
    for rule_id, channel_id in links:
        attached.setdefault(rule_id, []).append(channel_id)
    return [AlertRuleResponse.model_validate(r).model_copy(update={
        "notification_channel_ids": attached.get(r.rule_id, []),
        "condition_problem": service.problem(r.condition_definition or {})}) for r in rows]


@router.post("/rules", response_model=AlertRuleResponse, status_code=status.HTTP_201_CREATED,
             dependencies=[Depends(require_permission("alerts:create"))])
def create_alert_rule(data: AlertRuleCreate, db: Session = Depends(get_db),
                      current_user: User = Depends(get_current_user)):
    _check_scope(db, data, current_user)
    _check_name(db, data.rule_name, current_user)
    condition = data.condition_definition
    rule = AlertRule(
        bank_id=current_user.bank_id, sub_tenant_id=current_user.sub_tenant_id, created_by=current_user.user_id,
        alert_type=condition.metric, condition_definition=condition.model_dump(), threshold_value=condition.value,
        scope_id=data.connection_id or data.source_id or data.destination_id,
        evaluation_interval_minutes=CHECK_EVERY_MINUTES,
        **data.model_dump(exclude={"condition_definition", "notification_channel_ids"}))
    db.add(rule)
    db.flush()
    _set_channels(db, rule.rule_id, data.notification_channel_ids, current_user)
    db.commit()
    db.refresh(rule)
    return _responses(db, [rule])[0]


@router.get("/rules", response_model=AlertRuleListResponse)
def list_alert_rules(page: int = Query(1, ge=1), page_size: int = Query(50, ge=1, le=100),
                     db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    query = own(db.query(AlertRule), AlertRule, current_user).filter(AlertRule.is_deleted.is_(False))
    rows = query.order_by(AlertRule.created_at.desc()).offset((page - 1) * page_size).limit(page_size).all()
    return AlertRuleListResponse(rules=_responses(db, rows), total=query.count(), page=page, page_size=page_size)


@router.post("/rules/test", response_model=AlertRuleTestResponse,
             dependencies=[Depends(require_permission("alerts:create"))])
def test_alert_rule(data: AlertRuleTestRequest, db: Session = Depends(get_db),
                    current_user: User = Depends(get_current_user)):
    """Measure a condition now, without saving a rule or raising an alert."""
    _check_scope(db, data, current_user)
    probe = AlertRule(bank_id=current_user.bank_id, sub_tenant_id=current_user.sub_tenant_id,
                      **data.model_dump(exclude={"condition_definition"}))
    connections = service.in_scope(db, probe)
    states = service.check(db, data.condition_definition.model_dump(), connections)
    values = [RuleTestValue(connection_id=c.connection_id, connection_name=c.connection_name,
                            value=states[str(c.connection_id)]["value"],
                            condition_met=states[str(c.connection_id)]["met"]) for c in connections]
    return AlertRuleTestResponse(condition_met=any(v.condition_met for v in values), connections=values)


@router.get("/rules/{rule_id}", response_model=AlertRuleResponse)
def get_alert_rule(rule_id: UUID, db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    return _responses(db, [_find(db, rule_id, current_user)])[0]


@router.patch("/rules/{rule_id}", response_model=AlertRuleResponse,
              dependencies=[Depends(require_permission("alerts:update"))])
def update_alert_rule(rule_id: UUID, data: AlertRuleUpdate, db: Session = Depends(get_db),
                      current_user: User = Depends(get_current_user)):
    rule = _find(db, rule_id, current_user)
    changes = data.model_dump(exclude_unset=True, exclude={"notification_channel_ids"})
    if changes.get("rule_name"):
        _check_name(db, changes["rule_name"], current_user, but=rule_id)
    if data.condition_definition is not None:
        rule.alert_type, rule.threshold_value = data.condition_definition.metric, data.condition_definition.value
        rule.condition_type = "threshold"
    for field, value in changes.items():
        if value is not None or field in ("description", "auto_resolve_after_minutes"):
            setattr(rule, field, value)
    if data.notification_channel_ids is not None:
        _set_channels(db, rule_id, data.notification_channel_ids, current_user)
        db.flush()
    if (data.notification_channel_ids is not None or data.all_channels is not None) and not rule.all_channels and not _responses(db, [rule])[0].notification_channel_ids:
        raise HTTPException(status.HTTP_400_BAD_REQUEST, "Pick at least one channel, or all of them.")
    rule.updated_by = current_user.user_id
    db.commit()
    db.refresh(rule)
    return _responses(db, [rule])[0]


@router.delete("/rules/{rule_id}", status_code=status.HTTP_204_NO_CONTENT,
               dependencies=[Depends(require_permission("alerts:delete"))])
def delete_alert_rule(rule_id: UUID, db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    """The rule is no longer checked. Its alerts stay."""
    rule = _find(db, rule_id, current_user)
    rule.is_deleted, rule.is_active, rule.updated_by = True, False, current_user.user_id
    db.commit()


@router.get("/rules/{rule_id}/evaluations", response_model=AlertEvaluationListResponse)
def list_rule_evaluations(rule_id: UUID, page: int = Query(1, ge=1), page_size: int = Query(50, ge=1, le=100),
                          db: Session = Depends(get_db), current_user: User = Depends(get_current_user)):
    _find(db, rule_id, current_user)
    query = db.query(AlertEvaluation).filter(AlertEvaluation.rule_id == rule_id)
    rows = query.order_by(AlertEvaluation.evaluated_at.desc()).offset((page - 1) * page_size).limit(page_size).all()
    return AlertEvaluationListResponse(evaluations=[AlertEvaluationResponse.model_validate(r) for r in rows],
                                       total=query.count(), page=page, page_size=page_size)
