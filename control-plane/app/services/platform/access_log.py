"""The log of single calls: who used which tool, table or model, what was decided and why."""
from __future__ import annotations

import csv
import io
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Iterator, List, Optional
from uuid import UUID

from sqlalchemy import cast, func, or_
from sqlalchemy.dialects.postgresql import JSONB, insert
from sqlalchemy.orm import Session

from app.models.auth import User
from app.models.governance import AccessLog
from app.models.platform import Agent, ModuleSetting, Policy
from app.services.platform import access_alerts
from app.services.platform.access_tables import mine

LOST = "access_log_lost"
KEEP_DAYS = 365
FIELDS = ("at", "subject", "subject_name", "on_behalf_of", "on_behalf_of_name", "action", "engine", "target", "tables",
          "decision", "reason", "policy", "policy_name", "hidden")


def store(db: Session, bank_id: Optional[UUID], calls: List[Dict[str, Any]]) -> int:
    """Save calls. One that was sent before is not saved twice. Commits."""
    if not calls:
        return 0
    saved = db.execute(insert(AccessLog).values([{**c, "bank_id": bank_id} for c in calls])
                       .on_conflict_do_nothing(index_elements=["event_id"])).rowcount
    lost = [c for c in calls if c["decision"] == "lost"]
    if lost and saved:
        access_alerts.raise_(db, LOST, str(bank_id or "-"), bank_id=bank_id, severity="critical", title="The access log has a gap",
                             message=f"{lost[-1]['reason']} at {lost[-1]['at']:%Y-%m-%d %H:%M} UTC. The policy service could not reach "
                                     "the control plane for too long. The rules were applied all the same.")
    db.commit()
    return saved


def keep_days(options: Optional[Dict[str, Any]]) -> int:
    days = (options or {}).get("log_keep_days", KEEP_DAYS)
    return days if type(days) is int and 1 <= days <= 3650 else KEEP_DAYS


def purge(db: Session) -> int:
    """Delete what is older than each customer wants to keep, also where the module is off now. Commits."""
    wanted = {m.bank_id: keep_days(m.options) for m in db.query(ModuleSetting).filter(ModuleSetting.module == "access")}
    gone = 0
    for (bank_id,) in db.query(AccessLog.bank_id).distinct().all():
        before = datetime.now(timezone.utc) - timedelta(days=wanted.get(bank_id, KEEP_DAYS))
        gone += mine(db.query(AccessLog), AccessLog, bank_id).filter(AccessLog.at < before).delete(synchronize_session=False)
        db.commit()
    return gone


def search(db: Session, bank_id: Optional[UUID], *, since: Optional[datetime] = None, until: Optional[datetime] = None,
           subject: Optional[str] = None, decision: Optional[str] = None, about: Optional[str] = None, before_id: Optional[int] = None):
    query = mine(db.query(AccessLog), AccessLog, bank_id)
    if since:
        query = query.filter(AccessLog.at >= since)
    if until:
        query = query.filter(AccessLog.at < until)
    if subject:
        query = query.filter(or_(AccessLog.subject == subject, AccessLog.on_behalf_of == subject))
    if decision:
        query = query.filter(AccessLog.decision == decision)
    if about:  # part of a tool's name, or a whole table
        query = query.filter(or_(func.strpos(func.lower(AccessLog.target), about.lower()) > 0,
                                 AccessLog.tables.op("@>")(cast([about.lower()], JSONB))))
    if before_id:
        query = query.filter(AccessLog.access_log_id < before_id)
    return query.order_by(AccessLog.access_log_id.desc())


class Names:
    """The names that people know, for the ids in the log."""

    def __init__(self, db: Session, bank_id: Optional[UUID]):
        self.of = {f"agent:{s}": n for s, n in mine(db.query(Agent.external_subject, Agent.name), Agent, bank_id)}
        self.of.update((f"user:{i}", n) for i, n in mine(db.query(User.user_id, User.username), User, bank_id))
        self.policies = {str(i): n for i, n in mine(db.query(Policy.policy_id, Policy.name), Policy, bank_id)}

    def shown(self, row: AccessLog) -> Dict[str, Any]:
        return {"access_log_id": row.access_log_id, "at": row.at, "subject": row.subject, "subject_name": self.of.get(row.subject),
                "on_behalf_of": row.on_behalf_of, "on_behalf_of_name": self.of.get(row.on_behalf_of), "action": row.action,
                "engine": row.engine, "target": row.target, "tables": row.tables, "decision": row.decision, "reason": row.reason,
                "policy": row.policy, "policy_name": self.policies.get((row.policy or "").split("@")[0]), "hidden": row.hidden}


def as_csv(query, names: Names) -> Iterator[str]:
    """The rows as they are read, so that a long log does not fill the memory."""
    out = io.StringIO()
    writer = csv.writer(out)
    writer.writerow(FIELDS)
    for row in query.yield_per(1000):
        shown = names.shown(row)
        writer.writerow([_cell(shown[f]) for f in FIELDS])
        if out.tell() > 60_000:
            yield out.getvalue()
            out.seek(0)
            out.truncate()
    yield out.getvalue()


def _cell(value: Any) -> str:
    if isinstance(value, datetime):
        return value.isoformat()
    text = " ".join(value) if isinstance(value, list) else "" if value is None else str(value)
    # A spreadsheet runs a text that starts like this as a formula, and agents choose some of these names.
    return f"'{text}" if text[:1] in ("=", "+", "-", "@", "\t", "\r") else text
