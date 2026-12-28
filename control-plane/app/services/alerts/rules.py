"""Checks the alert rules and raises or resolves alerts.

A rule fires for a connection when its condition has held for the whole window. The state of
every connection is kept in the newest evaluation of the rule, so a restart loses nothing.
"""
from __future__ import annotations

import logging
import time
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional

from sqlalchemy.orm import Session

from app.models.alerting import AlertEvaluation, AlertHistory, AlertRule
from app.models.connection import Connection
from app.models.system import Alert
from app.services.alerts import measure

log = logging.getLogger(__name__)

KEEP_EVALUATIONS_DAYS = 7


def now() -> datetime:
    return datetime.now(timezone.utc)


def problem(definition: Dict[str, Any]) -> Optional[str]:
    """Why a condition cannot be checked, or None. Older rules may use what no longer exists."""
    if definition.get("metric") not in measure.METRICS:
        return f"The measurement \"{definition.get('metric')}\" does not exist. Create the rule again with another one."
    if definition.get("operator") not in measure.OPERATORS:
        return "The comparison of this rule is not supported."
    try:
        float(definition["value"])
    except (KeyError, TypeError, ValueError):
        return "The rule has no limit to compare with."
    return None


def in_scope(db: Session, rule: Any) -> List[Connection]:
    """The running connections the rule watches, only of the rule's own customer."""
    query = db.query(Connection).filter(
        Connection.bank_id == rule.bank_id, Connection.sub_tenant_id == rule.sub_tenant_id,
        Connection.is_deleted.is_(False), Connection.status == "active")
    if rule.scope_type == "connection":
        query = query.filter(Connection.connection_id == rule.connection_id)
    elif rule.scope_type == "source":
        query = query.filter(Connection.source_id == rule.source_id)
    elif rule.scope_type == "destination":
        query = query.filter(Connection.destination_id == rule.destination_id)
    return query.all()


def check(db: Session, definition: Dict[str, Any], connections: List[Connection]) -> Dict[str, Dict[str, Any]]:
    """The present value for every connection, and whether it is past the limit (None: not known)."""
    passes, limit = measure.OPERATORS[definition["operator"]], float(definition["value"])
    states = {}
    for conn in connections:
        found = measure.value(db, definition["metric"], conn)
        states[str(conn.connection_id)] = {"value": found, "met": None if found is None else passes(found, limit)}
    return states


def worst(definition: Dict[str, Any], states: Dict[str, Dict[str, Any]]) -> Optional[float]:
    values = [s["value"] for s in states.values() if s["value"] is not None]
    if not values:
        return None
    return min(values) if definition["operator"] in ("lt", "lte") else max(values)


def _carry_over(states: Dict[str, Dict[str, Any]], before: Dict[str, Dict[str, Any]], at: datetime) -> None:
    """Keep the time since when a connection has been in its present state."""
    for key, state in states.items():
        old = before.get(key) or {}
        if state["met"] is None and "met" in old:  # not known: neither past the limit for longer nor back
            state["met"], state["unknown"] = old["met"], True
        state["since"] = old["since"] if old.get("since") and old.get("met") == state["met"] else at.isoformat()


def _held_for(state: Dict[str, Any], at: datetime) -> timedelta:
    return at - datetime.fromisoformat(state["since"])


def resolve(db: Session, alert: Alert, reason: str, at: datetime) -> None:
    db.add(AlertHistory(alert_id=alert.alert_id, previous_status=alert.status, new_status="resolved",
                        changed_at=at, notes=reason))
    alert.resolved, alert.resolved_at, alert.resolution_notes = True, at, reason


def _title(rule: AlertRule, conn: Connection) -> str:
    return f"{rule.rule_name}: {conn.connection_name}"[:500]


def _message(db: Session, rule: AlertRule, conn: Connection, state: Dict[str, Any]) -> str:
    c = rule.condition_definition
    lines = measure.details(db, c["metric"], conn)
    if lines:
        return f"{measure.LABELS[c['metric']]}: {state['value']:g}.\n{lines}"
    held = f" for {rule.evaluation_window_minutes} minutes" if rule.evaluation_window_minutes > 1 else ""
    return (f"{measure.LABELS[c['metric']]} is {state['value']:g} and has been "
            f"{measure.SYMBOLS[c['operator']]} {float(c['value']):g}{held}.")


def _apply(db: Session, rule: AlertRule, connections: List[Connection], states: Dict[str, Dict[str, Any]],
           at: datetime) -> int:
    """Raise and resolve the alerts of one rule. Returns how many were raised."""
    mine = db.query(Alert).filter(Alert.bank_id == rule.bank_id, Alert.sub_tenant_id == rule.sub_tenant_id,
                                  Alert.alert_context["rule_id"].astext == str(rule.rule_id))
    open_alerts = {str(a.connection_id): a for a in mine.filter(Alert.resolved.is_(False))}
    quiet_since = at - timedelta(minutes=rule.cooldown_minutes or 0)
    resting = {str(cid) for (cid,) in mine.filter(Alert.resolved.is_(True), Alert.resolved_at > quiet_since)
               .with_entities(Alert.connection_id)}
    raised = 0
    for conn in connections:
        key = str(conn.connection_id)
        state, alert = states[key], open_alerts.pop(key, None)
        if state.get("unknown") or state["met"] is None:
            continue
        held = _held_for(state, at)
        if state["met"] and alert is None and key not in resting:
            if held < timedelta(minutes=rule.evaluation_window_minutes or 0):
                continue
            c = rule.condition_definition
            db.add(Alert(
                connection_id=conn.connection_id, bank_id=rule.bank_id, sub_tenant_id=rule.sub_tenant_id,
                alert_type=rule.alert_type, severity=rule.severity, title=_title(rule, conn),
                message=_message(db, rule, conn, state), triggered_at=at, acknowledged=False, resolved=False,
                alert_context={"rule_id": str(rule.rule_id), "rule_name": rule.rule_name, "metric": c["metric"],
                               "operator": c["operator"], "limit": float(c["value"]), "value": state["value"]}))
            raised += 1
        elif state["met"] and alert is not None and rule.condition_definition["metric"] in measure.DETAILS:
            alert.message = _message(db, rule, conn, state)  # other tables may be concerned by now
        elif not state["met"] and alert is not None and rule.auto_resolve:
            if held >= timedelta(minutes=rule.auto_resolve_after_minutes or 0):
                resolve(db, alert, "The condition cleared", at)
    if rule.auto_resolve:
        for alert in open_alerts.values():  # paused, deleted or no longer in the scope of the rule
            resolve(db, alert, "The connection is not running or not watched by the rule any more", at)
    return raised


def evaluate(db: Session, rule: AlertRule) -> None:
    started, at = time.monotonic(), now()
    definition = rule.condition_definition or {}
    row = AlertEvaluation(rule_id=rule.rule_id, evaluated_at=at, triggered=False, condition_met=False,
                          evaluation_data={}, evaluation_error=problem(definition))
    if row.evaluation_error is None:
        last = (db.query(AlertEvaluation).filter(AlertEvaluation.rule_id == rule.rule_id)
                .order_by(AlertEvaluation.evaluated_at.desc()).first())
        connections = in_scope(db, rule)
        states = check(db, definition, connections)
        before = (last.evaluation_data if last else None) or {}
        _carry_over(states, before.get("connections") or {} if before.get("condition") == definition else {}, at)
        raised = _apply(db, rule, connections, states, at)
        row.triggered = raised > 0
        row.condition_met = any(s["met"] for s in states.values())
        row.evaluated_value, row.threshold_value = worst(definition, states), float(definition["value"])
        row.evaluation_data = {"condition": definition, "connections": states}
        if states and row.evaluated_value is None:
            row.evaluation_error = "Nothing could be measured."
        if raised:
            rule.last_triggered_at = at
    row.evaluation_duration_ms = int((time.monotonic() - started) * 1000)
    rule.last_evaluated_at = at
    db.add(row)


def evaluate_due(db: Session) -> None:
    at = now()
    rules = db.query(AlertRule).filter(AlertRule.is_active.is_(True), AlertRule.is_deleted.is_(False)).all()
    due = [r.rule_id for r in rules if r.last_evaluated_at is None
           or at - r.last_evaluated_at >= timedelta(minutes=r.evaluation_interval_minutes or 1)]
    for rule_id in due:
        try:
            rule = db.get(AlertRule, rule_id)
            if rule is not None:
                evaluate(db, rule)
                db.commit()
        except Exception:
            db.rollback()
            log.exception("Alert rule %s could not be checked", rule_id)
    if due:
        db.query(AlertEvaluation).filter(
            AlertEvaluation.evaluated_at < at - timedelta(days=KEEP_EVALUATIONS_DAYS)).delete(synchronize_session=False)
        db.commit()
