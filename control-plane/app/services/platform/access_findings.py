"""Findings: things a person should look at. A report opens them and closes them again."""
from __future__ import annotations

import hashlib
from dataclasses import dataclass, field
from typing import Any, Dict, Iterable, List, Optional, Sequence
from uuid import UUID

from sqlalchemy import func, select
from sqlalchemy.orm import Session

from app.models.platform import NO_BANK, Finding
from app.services.platform import evidence
from app.services.platform.access_tables import mine

REPORT = "report"
SHOWN = 100  # longest list kept in a finding


@dataclass
class Found:
    kind: str
    severity: str  # low | medium | high
    subject: str
    title: str
    detail: Dict[str, Any] = field(default_factory=dict)


def _key(found: Found) -> str:
    text = f"{found.kind}:{found.subject}"
    return text if len(text) <= 255 else f"{found.kind}:{hashlib.sha256(text.encode()).hexdigest()}"


def shorten(items: Sequence[Any]) -> Dict[str, Any]:
    return {"count": len(items), "items": list(items[:SHOWN])}


def sync(db: Session, bank_id: Optional[UUID], module: str, kinds: Iterable[str], found: List[Found],
         subject: Optional[str] = None, close: bool = True) -> Dict[str, int]:
    """Make the open findings of these kinds match ``found``. Joins the caller's transaction.

    A finding a person resolved stays resolved until its facts change, or until the problem
    has gone away and come back. ``close=False`` is for a report that did not see everything.
    """
    db.execute(select(func.pg_advisory_xact_lock(func.hashtext(f"findings:{bank_id or NO_BANK}:{module}"))))
    query = mine(db.query(Finding), Finding, bank_id).filter(Finding.module == module, Finding.kind.in_(list(kinds)))
    if subject is not None:
        query = query.filter(Finding.subject == subject)
    known = {row.dedupe_key: row for row in query}
    opened = closed = 0
    seen = set()
    for item in found:
        key = _key(item)
        seen.add(key)
        facts = hashlib.sha256(evidence.canonical([item.severity, item.detail]).encode()).hexdigest()
        detail = {**item.detail, "facts": facts}
        row = known.get(key)
        if row is None:
            db.add(Finding(bank_id=bank_id, module=module, kind=item.kind, severity=item.severity,
                           subject=item.subject[:512], title=item.title[:500], detail=detail, dedupe_key=key))
            opened += 1
            continue
        if row.status != "open":
            before = row.detail or {}
            if before.get("resolved_by") != REPORT and before.get("facts") == facts:
                continue
            opened += 1
        elif (row.detail or {}).get("facts") == facts and row.title == item.title[:500]:
            continue
        row.status, row.severity, row.title, row.detail = "open", item.severity, item.title[:500], detail
    if close:
        for key, row in known.items():
            if key in seen or (row.status != "open" and (row.detail or {}).get("resolved_by") == REPORT):
                continue
            closed += row.status == "open"
            row.status, row.detail = "resolved", {**(row.detail or {}), "resolved_by": REPORT}
    db.flush()
    return {"opened": opened, "closed": closed}


def resolve(db: Session, bank_id: Optional[UUID], module: str, finding_id: UUID, who: str) -> Optional[Finding]:
    row = (mine(db.query(Finding), Finding, bank_id)
           .filter(Finding.module == module, Finding.finding_id == finding_id).with_for_update().first())
    if row is None:
        return None
    if row.status == "open":
        row.status, row.detail = "resolved", {**(row.detail or {}), "resolved_by": who}
        evidence.append(db, bank_id=bank_id, actor=who, kind="finding_resolved", subject=row.subject,
                        body={"finding_id": str(row.finding_id), "kind": row.kind, "title": row.title})
    db.commit()
    return row


def listed(db: Session, bank_id: Optional[UUID], module: str, status: Optional[str], limit: int) -> List[Dict[str, Any]]:
    query = mine(db.query(Finding), Finding, bank_id).filter(Finding.module == module)
    if status:
        query = query.filter(Finding.status == status)
    return [shown(row) for row in query.order_by(Finding.created_at.desc()).limit(limit)]


def shown(row: Finding) -> Dict[str, Any]:
    return {"finding_id": row.finding_id, "kind": row.kind, "severity": row.severity, "subject": row.subject,
            "title": row.title, "detail": {k: v for k, v in (row.detail or {}).items() if k != "facts"},
            "status": row.status, "created_at": row.created_at}
