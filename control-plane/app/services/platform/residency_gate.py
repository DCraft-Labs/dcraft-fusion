"""Stops data before it is copied to a region where it must not go.

``require`` is called before a connection is created, started or changed. ``sweep`` looks at the
connections that already run, because a rule, a tag or a region can change later.
Only rules for everybody (``*``) and every engine limit where data is stored; a rule for certain
people or engines limits who may read it from where.
"""
from __future__ import annotations

import logging
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional, Sequence
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy.orm import Session, joinedload

from app.models.connection import Connection, Stream
from app.models.platform import ModuleSetting, Policy
from app.models.source_destination import Destination, Source
from app.services.platform import access_alerts, access_findings, evidence, policyd, residency_copies, residency_keys, residency_places
from app.services.platform.access_findings import Found, shorten
from app.services.platform.access_tables import mine

log = logging.getLogger(__name__)
KIND = "copy_outside_region"
ALERT = "residency_breach"
SHOWN = 5


def _rules(db: Session, bank_id: Optional[UUID]) -> List[Policy]:
    """Rules about where data may be stored. Empty when the module is off."""
    module = mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "residency").first()
    if module is None or not module.enabled:
        return []
    rows = mine(db.query(Policy), Policy, bank_id).filter(Policy.module == "residency", Policy.mode != "off")
    return [p for p in rows if "*" in ((p.scope or {}).get("subjects") or []) and not (p.scope or {}).get("engines")]


def _judge(db: Session, bank_id: Optional[UUID], connections: Sequence[Connection],
           only: Optional[Stream] = None) -> Dict[UUID, List[Dict[str, Any]]]:
    """What is wrong with each connection. Raises ``policyd.Unavailable``."""
    sent = residency_copies.build(db, bank_id, connections, only)
    wrong: Dict[UUID, List[Dict[str, Any]]] = {c.connection_id: [] for c in connections}
    for item, answer in zip(sent, policyd.may_copy(bank_id, [s.copy for s in sent])):
        refused = answer["decision"] == "deny"
        watched = [w["reason"] for w in answer.get("watched") or []]
        if refused or watched:
            wrong[item.connection.connection_id].append({
                "table": item.copy["names"][0], "place": item.spots[0].place, "refused": refused,
                "pause": bool(answer.get("pause")), "reason": answer.get("reason") if refused else watched[0]})
    return wrong


def require(db: Session, connection: Connection, only: Optional[Stream] = None) -> None:
    """Refuse the change when an enforced rule forbids the copy. Call it before the commit.

    In watch mode the change goes through, with a finding and an alert.
    """
    db.flush()
    destination = db.get(Destination, connection.destination_id)
    residency_keys.require(db, connection.bank_id, destination)
    _require(db, connection.bank_id, [connection], destination, only)


def require_destination(db: Session, destination: Destination) -> None:
    """The address of a destination changed: may its running connections still write there?"""
    db.flush()
    running = db.query(Connection).filter(Connection.destination_id == destination.destination_id,
                                          Connection.is_deleted.is_(False), Connection.status == "active").all()
    for bank_id in {c.bank_id for c in running}:
        residency_keys.require(db, bank_id, destination)
        _require(db, bank_id, [c for c in running if c.bank_id == bank_id], destination, None)


def _require(db: Session, bank_id: Optional[UUID], connections: List[Connection], destination: Destination,
             only: Optional[Stream]) -> None:
    rules = _rules(db, bank_id)
    if not rules or not connections:
        return
    sources = db.query(Source).filter(Source.source_id.in_({c.source_id for c in connections})).all()
    for spot in [residency_places.spot_of(destination), *residency_places.embeddings_of(destination),
                 *(s for source in sources for s in residency_places.services_of(source))]:
        residency_places.look(db, bank_id, spot)
    try:
        wrong = _judge(db, bank_id, connections, only)
    except policyd.Unavailable as exc:
        if any(p.mode == "enforce" for p in rules):
            raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=(
                f"The rules on data regions cannot be checked now, so nothing was changed: {exc}")) from exc
        log.warning("Residency rules in watch mode were not checked: %s", exc)
        return
    refused = [w for items in wrong.values() for w in items if w["refused"]]
    if refused:
        text = "; ".join(w["reason"] for w in refused[:SHOWN])
        more = f" and {len(refused) - SHOWN} more" if len(refused) > SHOWN else ""
        raise HTTPException(status.HTTP_409_CONFLICT, detail=(
            f"A data residency rule forbids this copy. {text}{more}. Choose another destination, check the "
            "columns for personal data, or ask the person responsible for the rule."))
    if only is None:
        for c in connections:
            _report(db, bank_id, c, wrong[c.connection_id])


def _report(db: Session, bank_id: Optional[UUID], connection: Connection, wrong: List[Dict[str, Any]],
            paused: bool = False) -> None:
    """Keep one finding and one alert per connection in step with the facts."""
    subject = f"connection:{connection.connection_id}"
    found = []
    if wrong:
        found = [Found(kind=KIND, severity="high", subject=subject,
                       title=f"{connection.connection_name} copies {len(wrong)} table{'s' * (len(wrong) != 1)} "
                             "to a region that a rule does not allow",
                       detail={"connection_id": str(connection.connection_id), "tables": shorten(
                           [{k: w[k] for k in ("table", "place", "refused", "reason")} for w in wrong])})]
    access_findings.sync(db, bank_id, "residency", [KIND], found, subject=subject, close=not paused)
    _alert(db, connection, wrong, paused)


def _alert(db: Session, connection: Connection, wrong: List[Dict[str, Any]], paused: bool) -> None:
    key = str(connection.connection_id)
    if not wrong:
        return access_alerts.close(db, ALERT, key, "No rule forbids the copy any more")
    refused = any(w["refused"] for w in wrong)
    what = "The connection was paused." if paused else (
        "The connection still runs: the rule only alerts. Pause it, or correct the region or the rule." if refused
        else "The rule is only being watched, so nothing was stopped.")
    access_alerts.raise_(
        db, ALERT, key, connection=connection, severity="critical" if refused else "warning",
        title=f"{connection.connection_name} copies data to a region that is not allowed",
        message="\n".join([what, *(w["reason"] for w in wrong[:SHOWN])]),
        context={"tables": [w["table"] for w in wrong[:100]], "paused": paused})


def wrong_now(db: Session, bank_id: Optional[UUID], connection: Connection) -> List[Dict[str, Any]]:
    """What the rules say about one connection, for the screen. Raises ``policyd.Unavailable``."""
    return _judge(db, bank_id, [connection])[connection.connection_id] if _rules(db, bank_id) else []


def sweep(db: Session, bank_id: Optional[UUID]) -> Dict[str, int]:
    """Check every running connection of one customer. Commits. Raises ``policyd.Unavailable``."""
    counts = {"checked": 0, "wrong": 0, "paused": 0}
    residency_keys.report(db, bank_id)
    rules = _rules(db, bank_id)
    if rules:
        residency_places.look_due(db, bank_id)
    running = (mine(db.query(Connection), Connection, bank_id)
               .options(joinedload(Connection.source), joinedload(Connection.destination))
               .filter(Connection.is_deleted.is_(False), Connection.status == "active").all())
    wrong = _judge(db, bank_id, running) if rules else {c.connection_id: [] for c in running}
    for connection in running:
        items = wrong[connection.connection_id]
        pause = any(w["refused"] and w["pause"] for w in items)
        _report(db, bank_id, connection, items, paused=pause)
        if pause:
            _pause(db, bank_id, connection, items)
        counts["checked"] += 1
        counts["wrong"] += bool(items)
        counts["paused"] += pause
        db.commit()
    return counts


def _pause(db: Session, bank_id: Optional[UUID], connection: Connection, items: List[Dict[str, Any]]) -> None:
    from app.api.connections import _stop_worker_streaming  # that file imports this one

    connection.status, connection.paused_at = "paused", datetime.now(timezone.utc)
    connection.pause_reason = f"A data residency rule forbids the copy: {items[0]['reason']}"
    evidence.append(db, bank_id=bank_id, actor="service:control-plane", kind="residency_pause",
                    subject=f"connection:{connection.connection_id}",
                    body={"tables": [w["table"] for w in items[:100]], "reason": items[0]["reason"]})
    _stop_worker_streaming(connection)
    log.warning("Paused connection %s: a residency rule forbids its destination", connection.connection_id)
