"""What AI tools say about themselves: approved once, and looked at again by a person when it changes.

The policy service compares and reports, see ``toolguard/watch.go``. Orders that were found in the
answer of a tool arrive as counts; their text stays in the policy service.
"""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func, select
from sqlalchemy.orm import Session

from app.models.governance import ToolPin
from app.models.platform import ModuleSetting
from app.services.platform import access_alerts, evidence
from app.services.platform.access_tables import mine

CHANGED, ANSWER = "tool_changed", "tool_answer_orders"
MOST = 20_000  # tools of one customer


class Moved(Exception):
    """The tool changed again after the person looked at it."""


def mode(options: Optional[Dict[str, Any]], name: str) -> str:
    value = (options or {}).get(name)
    return value if value in ("watch", "block") else "off"


def watched(options: Optional[Dict[str, Any]]) -> bool:
    return mode(options, "tool_changes") != "off"


def _options(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    row = mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "access").first()
    return row.options if row and row.enabled else {}


def for_bundle(db: Session, bank_id: Optional[UUID]) -> Dict[str, Dict[str, str]]:
    rows = mine(db.query(ToolPin.tool, ToolPin.state, ToolPin.approved_hash, ToolPin.seen_hash), ToolPin, bank_id)
    return {r.tool: {"state": r.state, "approved": r.approved_hash or "", "seen": r.seen_hash or ""} for r in rows}


def _key(bank_id: Optional[UUID], tool: str) -> str:
    return f"{bank_id or '-'}:{tool}"


def store(db: Session, bank_id: Optional[UUID], definitions: List[Dict[str, Any]], answers: List[Dict[str, Any]]) -> int:
    """Save what the policy service saw. Returns how many tools wait for a person now. Commits."""
    options = _options(db, bank_id)
    waiting = 0
    if watched(options) and definitions:
        # Several copies of the policy service see the same change.
        db.execute(select(func.pg_advisory_xact_lock(func.hashtext(f"tool_pins:{bank_id or '-'}"))))
        rows = {r.tool: r for r in mine(db.query(ToolPin), ToolPin, bank_id).filter(ToolPin.tool.in_([d["tool"] for d in definitions]))}
        room = MOST - mine(db.query(func.count(ToolPin.tool_pin_id)), ToolPin, bank_id).scalar()
        for d in definitions:
            row = rows.get(d["tool"])
            if row is None:
                if room <= 0:
                    continue
                room -= 1
                row = rows[d["tool"]] = ToolPin(bank_id=bank_id, tool=d["tool"], state="waiting")
                db.add(row)
            waiting += _seen(db, row, d, mode(options, "tool_changes") == "block")
    for a in answers:
        _answer(db, bank_id, a)
    db.commit()
    return waiting


def _seen(db: Session, row: ToolPin, d: Dict[str, Any], block: bool) -> bool:
    if d["hash"] in (row.approved_hash, row.seen_hash):
        return False
    now = datetime.now(timezone.utc)
    first = row.approved_hash is None and row.seen_hash is None
    if first and not d["suspicious"]:
        row.state, row.approved_hash, row.approved_text, row.decided_at = "approved", d["hash"], d["text"], now
        return False
    row.state, row.seen_hash, row.seen_text, row.seen_at = "waiting", d["hash"], d["text"], now
    row.found = {"rules": d["rules"], "why": d["why"], "passage": d["passage"]} if d["suspicious"] else {}
    evidence.append(db, bank_id=row.bank_id, actor="service:policyd", kind="tool_changed", subject=f"tool:{row.tool}"[:500],
                    body={"approved": row.approved_hash, "seen": d["hash"], "rules": d["rules"], "first": first})
    what = "gives orders to the model" if d["suspicious"] else "changed its description"
    access_alerts.raise_(
        db, CHANGED, _key(row.bank_id, row.tool), bank_id=row.bank_id, severity="critical" if d["suspicious"] else "warning",
        title=f"The AI tool {row.tool[:200]} {what}",
        message=(f"Its text was checked: {d['why']}. " if d["suspicious"] else "")
        + ("Agents cannot use it until a person approves the text" if block else "Agents can still use it, because changes are only watched")
        + ". Compare the texts under AI access, Tools.", context={"tool": row.tool})
    return True


def _answer(db: Session, bank_id: Optional[UUID], a: Dict[str, Any]) -> None:
    key = _key(bank_id, a["tool"])
    before = access_alerts.context_of(db, ANSWER, key)
    count = int(before.get("count") or 0) + a["count"]
    rules = sorted({*(before.get("rules") or []), *a["rules"]})
    stopped = "were held back" if a["blocked"] else "were passed on, because answers are only watched"
    access_alerts.raise_(
        db, ANSWER, key, bank_id=bank_id, severity="warning" if a["blocked"] else "critical",
        title=f"Answers of {a['tool'][:200]} give orders to the model",
        message=f"{count} answer{'s' * (count != 1)} so far. The last: {a['why']}. They {stopped}. Somebody may have written "
                "the orders into the data that the tool reads. The access log shows who called it.",
        context={"tool": a["tool"], "count": count, "rules": rules})


def listed(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """Without the texts, which can be long. What waits for a person comes first."""
    rows = mine(db.query(ToolPin.tool_pin_id, ToolPin.tool, ToolPin.state, ToolPin.approved_hash, ToolPin.found, ToolPin.seen_at,
                         ToolPin.decided_by, ToolPin.decided_at, ToolPin.created_at), ToolPin, bank_id).all()
    order = {"waiting": 0, "refused": 1, "approved": 2}
    return [{"tool_pin_id": r.tool_pin_id, "tool": r.tool, "state": r.state, "changed": r.approved_hash is not None and r.state != "approved",
             "why": (r.found or {}).get("why") if r.state != "approved" else None, "seen_at": r.seen_at, "decided_by": r.decided_by,
             "decided_at": r.decided_at, "first_seen_at": r.created_at}
            for r in sorted(rows, key=lambda r: (order.get(r.state, 0), r.tool))]


def shown(row: ToolPin) -> Dict[str, Any]:
    return {"tool_pin_id": row.tool_pin_id, "tool": row.tool, "state": row.state, "approved_text": row.approved_text,
            "seen_text": row.seen_text, "seen_hash": row.seen_hash, "found": row.found or None, "seen_at": row.seen_at,
            "decided_by": row.decided_by, "decided_at": row.decided_at}


def get(db: Session, bank_id: Optional[UUID], pin_id: UUID, lock: bool = False) -> Optional[ToolPin]:
    query = mine(db.query(ToolPin), ToolPin, bank_id).filter(ToolPin.tool_pin_id == pin_id)
    return (query.with_for_update() if lock else query).first()


def decide(db: Session, row: ToolPin, seen_hash: str, approve: bool, who: str) -> None:
    """Approve or refuse the text that was seen last. Joins the caller's transaction."""
    if row.seen_hash != seen_hash:
        raise Moved()
    body = {"approved_before": row.approved_hash, "seen": seen_hash, "rules": (row.found or {}).get("rules") or []}
    if approve:
        row.state, row.approved_hash, row.approved_text = "approved", row.seen_hash, row.seen_text
        row.seen_hash = row.seen_text = None
        row.found = {}
    else:
        row.state = "refused"
    row.decided_by, row.decided_at = who, datetime.now(timezone.utc)
    evidence.append(db, bank_id=row.bank_id, actor=who, kind="tool_approved" if approve else "tool_refused",
                    subject=f"tool:{row.tool}"[:500], body=body)
    access_alerts.close(db, CHANGED, _key(row.bank_id, row.tool), f"The text was {'approved' if approve else 'refused'} by a person")


def forget(db: Session, row: ToolPin, who: str) -> None:
    """The tool counts as new when it is seen again. Joins the caller's transaction."""
    evidence.append(db, bank_id=row.bank_id, actor=who, kind="tool_forgotten", subject=f"tool:{row.tool}"[:500],
                    body={"approved": row.approved_hash, "seen": row.seen_hash, "state": row.state})
    access_alerts.close(db, CHANGED, _key(row.bank_id, row.tool), "The tool was taken off the list")
    db.delete(row)
