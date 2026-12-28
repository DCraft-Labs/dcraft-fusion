"""The rules every customer starts with. They watch all connections, also ones that are made later, and are
sent to every active channel. A person can change, switch off or delete them; they do not come back."""
from __future__ import annotations

from typing import Any, Dict, List, NamedTuple

from sqlalchemy.orm import Session

from app.models.alerting import AlertRule
from app.models.connection import Connection


class Default(NamedTuple):
    key: str
    name: str
    severity: str
    metric: str
    limit: float
    window: int  # minutes the condition must hold
    description: str


DEFAULTS: List[Default] = [
    Default("worker_silent", "The capture worker does not report", "critical", "minutes_since_worker_reported", 10, 1,
            "Nobody reads the source. Changes wait there until a worker is back."),
    Default("first_load", "The first load of a table failed", "error", "failed_first_load_tables", 0, 5,
            "The table is missing in the copy until its load is started again."),
    Default("lag", "Changes arrive more than 15 minutes late", "error", "replication_lag_seconds", 900, 10,
            "Changes were read at the source but are not written yet."),
    Default("tables_behind", "Tables are behind their source", "error", "tables_behind", 0, 1,
            "Rows that are at the source are not in the copy after the time allowed for the table (30 minutes unless you set another)."),
    Default("lost_rows", "A table lost many rows", "error", "tables_lost_rows", 0, 1,
            "The copy has 30 % fewer rows than within the last day, unless you set another limit."),
    Default("emptier", "Many values are suddenly empty", "warning", "tables_emptier", 0, 1,
            "A column has at least 20 percentage points more empty values than usual, unless you set another limit."),
    Default("bad_values", "Columns hold values that seem wrong", "warning", "tables_bad_values", 0, 1,
            "For tables where the look at values is switched on: a column holds placeholders, empty texts or mixed spellings. "
            "Say on the table that it is normal, or make it a rule of its data contract."),
    Default("broken_links", "Rows point at rows that do not exist", "warning", "tables_broken_links", 0, 1,
            "For tables where the look at links is switched on: rows have waited longer than allowed for the row they point at."),
    Default("breaking_schema", "A breaking schema change waits for review", "warning", "breaking_schema_changes", 0, 1,
            "A column or table was removed or changed its type at the source."),
]


def rule_of(d: Default, bank_id: Any, sub_tenant_id: Any) -> AlertRule:
    condition: Dict[str, Any] = {"metric": d.metric, "operator": "gt", "value": d.limit}
    return AlertRule(bank_id=bank_id, sub_tenant_id=sub_tenant_id, rule_name=d.name, description=d.description, alert_type=d.metric,
                     severity=d.severity, scope_type="global", condition_type="threshold", condition_definition=condition,
                     threshold_value=d.limit, evaluation_interval_minutes=1, evaluation_window_minutes=d.window, cooldown_minutes=15,
                     auto_resolve=True, is_active=True, default_key=d.key, all_channels=True)


def ensure(db: Session) -> None:
    """Every customer with a connection gets each rule once, also after an update that brings a new one."""
    owners = {tuple(o) for o in db.query(Connection.bank_id, Connection.sub_tenant_id).filter(Connection.is_deleted.is_(False)).distinct()}
    there = {tuple(r) for r in db.query(AlertRule.bank_id, AlertRule.sub_tenant_id, AlertRule.default_key).filter(AlertRule.default_key.isnot(None))}
    missing = [(d, o) for o in owners for d in DEFAULTS if (*o, d.key) not in there]
    for d, owner in missing:
        db.add(rule_of(d, *owner))
    if missing:
        db.commit()
