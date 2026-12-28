"""Puts alerts under the alert that explains them, so that one cause is one message.

The rule: a cause explains the symptoms of what it stops, on the same source, destination, worker or
connection. The same problem on several connections of one source (or destination, writer, worker) is one
problem too. An alert under a cause stays in the list but is not sent. When the cause has ended and the
alert is still open after ``GRACE``, it stands for itself again and is sent.
"""
from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from typing import Dict, FrozenSet, List, NamedTuple, Optional, Tuple
from uuid import UUID

from sqlalchemy import or_
from sqlalchemy.orm import Session, joinedload

from app.models.alerting import AlertHistory, AlertRule
from app.models.connection import Connection
from app.models.source_destination import Destination
from app.models.system import Alert
from app.services.alerts.severity import RANK, known

GRACE = timedelta(minutes=30)  # after the cause is gone, what waited has to be caught up
EARLIER = timedelta(hours=1)  # a symptom can be noticed before its cause, but not long before
SAME_MOMENT = timedelta(hours=1)  # the same trouble in several tables

SYMPTOMS = frozenset({"replication_lag_seconds", "changes_waiting", "throughput_events_per_sec",
                      "minutes_since_last_commit", "tables_behind"})
WORKER = "minutes_since_worker_reported"
STOPPED = "capture_stopped"
NOT_SERVED = "connection_not_served"
WRITE_FAILED = frozenset({"sink_stuck", "connect_write_failed"})


class Cause(NamedTuple):
    rank: int
    same: str  # what alerts of this kind must share to be one problem
    where: str  # what a symptom must share with it
    explains: FrozenSet[str]


CAUSES: Dict[str, Cause] = {
    "buffer_unavailable": Cause(0, "customer", "customer", SYMPTOMS | WRITE_FAILED | {STOPPED, NOT_SERVED, WORKER}),
    WORKER: Cause(1, "worker", "source", SYMPTOMS | {STOPPED}),
    STOPPED: Cause(2, "source", "source", SYMPTOMS),
    NOT_SERVED: Cause(3, "writer", "connection", SYMPTOMS | WRITE_FAILED),
    "sink_stuck": Cause(4, "destination", "destination", SYMPTOMS),
    "connect_write_failed": Cause(4, "destination", "destination", SYMPTOMS),
}
# One alert per table: several of one connection within an hour are one message.
PER_TABLE = frozenset({"sink_dead_letter", "sink_misfit", "sink_reload_kept", "sink_guard_lost", "sink_replay",
                       "connect_rows_kept", "connect_not_emptied", "transform_without_effect"})


@dataclass(frozen=True)
class Item:
    id: UUID
    kind: str
    owner: Tuple[Optional[UUID], Optional[UUID]]
    connection: Optional[UUID]
    at: datetime
    severity: int  # 0 is the worst
    audience: Optional[str] = None  # the rule, when only the channels of this rule are told
    resolved_at: Optional[datetime] = None


class Place(NamedTuple):
    source: Optional[UUID] = None
    destination: Optional[UUID] = None
    writer: Optional[str] = None
    worker: Optional[str] = None


def _share(what: str, a: Item, b: Item, places: Dict[UUID, Place]) -> bool:
    if what == "customer":
        return True
    if a.connection is None or b.connection is None:
        return False
    if a.connection == b.connection:
        return True
    if what == "connection":
        return False
    one, two = (getattr(places.get(i.connection, Place()), what) for i in (a, b))
    return one is not None and one == two


def _order(item: Item) -> tuple:
    cause = CAUSES.get(item.kind)
    return (cause.rank if cause else 9, item.at, str(item.id))


def _same_owner(cause: Item, item: Item) -> bool:
    if cause.owner == item.owner:
        return True
    return cause.connection is None and cause.owner == (item.owner[0], None)  # it concerns the whole customer


def _explains(cause: Item, item: Item, places: Dict[UUID, Place]) -> bool:
    if not _same_owner(cause, item) or (cause.audience is not None and cause.audience != item.audience):
        return False  # whoever would have been told about the item must hear about the cause
    if cause.kind == item.kind:
        if cause.resolved_at is not None or cause.severity > item.severity:
            return False
        if item.kind in PER_TABLE:
            return cause.connection == item.connection and item.at - cause.at <= SAME_MOMENT
        return item.kind in CAUSES and _share(CAUSES[item.kind].same, cause, item, places)
    kind = CAUSES.get(cause.kind)
    if kind is None or item.kind not in kind.explains or not _share(kind.where, cause, item, places):
        return False
    return item.at >= cause.at - EARLIER and (cause.resolved_at is None or item.at <= cause.resolved_at + GRACE)


def arrange(items: List[Item], places: Dict[UUID, Place], now: datetime) -> Dict[UUID, Optional[UUID]]:
    """The cause of every open item, or None when it stands for itself."""
    ordered = sorted((i for i in items if i.resolved_at is None or now - i.resolved_at <= GRACE), key=_order)
    heads: Dict[UUID, Optional[UUID]] = {}
    causes = [i for i in ordered if i.kind in CAUSES or i.kind in PER_TABLE]
    for item in ordered:
        found = next((c for c in causes if _order(c) < _order(item) and _explains(c, item, places)), None)
        # The cause may have a cause itself, which was looked at before.
        heads[item.id] = (heads.get(found.id) or found.id) if found else None
    return {i.id: heads[i.id] for i in ordered if i.resolved_at is None}


# ---------------------------------------------------------------- database


def _writer(dest: Optional[Destination]) -> Optional[str]:
    from app import connectors
    from app.services.platform import connect_tables

    if dest is None:
        return None
    kind = connect_tables.kind_of(dest)
    return "postgres" if kind in connect_tables.POSTGRES else "connect" if connectors.find("destination", kind) else "lake"


def _places(db: Session, ids: set) -> Dict[UUID, Place]:
    rows = db.query(Connection).options(
        joinedload(Connection.source), joinedload(Connection.destination).joinedload(Destination.connector_definition)).filter(
        Connection.connection_id.in_(ids)).all() if ids else []
    return {c.connection_id: Place(c.source_id, c.destination_id, _writer(c.destination),
                                   ((c.source.config if c.source else None) or {}).get("assigned_worker_id")) for c in rows}


def run(db: Session) -> None:
    now = datetime.now(timezone.utc)
    alerts = {a.alert_id: a for a in db.query(Alert).filter(or_(
        Alert.resolved.isnot(True), (Alert.resolved_at > now - GRACE) & Alert.alert_type.in_(CAUSES)))}
    if not alerts:
        return
    everyone = {str(r) for (r,) in db.query(AlertRule.rule_id).filter(AlertRule.all_channels.is_(True))}

    def audience(alert: Alert) -> Optional[str]:
        rule = (alert.alert_context or {}).get("rule_id")
        return None if rule is None or rule in everyone else rule

    items = [Item(a.alert_id, a.alert_type, (a.bank_id, a.sub_tenant_id), a.connection_id, a.triggered_at, RANK[known(a.severity)],
                  audience(a), a.resolved_at if a.resolved else None) for a in alerts.values()]
    for alert_id, cause_id in arrange(items, _places(db, {i.connection for i in items if i.connection}), now).items():
        alert = alerts[alert_id]
        if alert.cause_alert_id == cause_id:
            continue
        alert.cause_alert_id = cause_id
        note = f"Explained by: {alerts[cause_id].title}" if cause_id else "Stands for itself: what explained it has ended"
        db.add(AlertHistory(alert_id=alert_id, previous_status=alert.status, new_status=alert.status, changed_at=now, notes=note))
    db.commit()
