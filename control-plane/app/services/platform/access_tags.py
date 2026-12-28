"""Stores what the personal-data scan suggests. A person's decision always stays."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import ColumnTag, PlatformJob
from app.services.platform import access_findings, access_scans
from app.services.platform.access_findings import Found
from app.services.platform.access_tables import mine

DETECTOR = "detector"
SEVERE = ("aadhaar", "pan", "card", "ssn", "nino", "passport")


class StaleJob(Exception):
    """The scan job is over, or another attempt took it."""


def store(db: Session, job_id: UUID, attempt: int, guesses: List[Any], rows: int = 0, complete: bool = False) -> Dict[str, int]:
    """Save the suggestions of one running scan. Commits."""
    job = db.query(PlatformJob).filter(PlatformJob.job_id == job_id).with_for_update().first()
    if (job is None or job.kind != "scan_personal" or job.status != "running" or job.attempts != attempt
            or not job.table_ref):
        raise StaleJob(str(job_id))
    ref = job.table_ref.lower()
    known: Dict[str, List[ColumnTag]] = {}
    for row in mine(db.query(ColumnTag), ColumnTag, job.bank_id).filter(ColumnTag.table_ref == ref).with_for_update():
        known.setdefault(row.column_name.lower(), []).append(row)
    counts = {"suggested": 0, "kept": 0, "undecided": 0}
    new: List[ColumnTag] = []
    for guess in guesses:
        before = known.get(guess.column.lower(), [])
        if any(r.set_by != DETECTOR or r.confirmed for r in before):
            counts["kept"] += 1
            continue
        # One sample without a hit does not undo an earlier sample that had some.
        if guess.tag != "personal" and any(r.tag == "personal" for r in before):
            counts["kept"] += 1
            continue
        same = next((r for r in before if r.tag == guess.tag), None)
        for row in before:
            if row is not same:
                db.delete(row)
        if not guess.tag:
            counts["undecided"] += 1  # no tag: rules go on treating the column as unchecked
            continue
        if same is None:
            db.flush()
            same = ColumnTag(table_ref=ref, column_name=guess.column, tag=guess.tag, set_by=DETECTOR,
                             bank_id=job.bank_id)
            db.add(same)
            if guess.tag == "personal":
                new.append(same)
        same.kind, same.confidence = guess.kind or None, guess.confidence
        counts["suggested"] += 1
    db.flush()
    access_scans.remember(db, job, [g.column for g in guesses], rows, complete)
    if new:
        access_scans.tell_found(db, job.bank_id, ref, new, any(t.kind in SEVERE for t in new))
    refresh_findings(db, job.bank_id, ref)
    db.commit()
    return counts


def refresh_findings(db: Session, bank_id: Optional[UUID], table_ref: Optional[str] = None) -> Dict[str, int]:
    """One finding per table with personal columns that nobody has confirmed yet."""
    query = mine(db.query(ColumnTag), ColumnTag, bank_id).filter(
        ColumnTag.set_by == DETECTOR, ColumnTag.confirmed.is_(False), ColumnTag.tag == "personal")
    if table_ref:
        query = query.filter(ColumnTag.table_ref == table_ref)
    tables: Dict[str, List[ColumnTag]] = {}
    for row in query.order_by(ColumnTag.table_ref, ColumnTag.column_name):
        tables.setdefault(row.table_ref, []).append(row)
    found = [Found(kind="personal_data", subject=ref,
                   severity="high" if any(r.kind in SEVERE for r in rows) else "medium",
                   title=f"{ref} seems to hold personal data in {len(rows)} column{'s' * (len(rows) != 1)}",
                   detail={"columns": access_findings.shorten(
                       [{"column": r.column_name, "kind": r.kind, "confidence": r.confidence} for r in rows])})
             for ref, rows in tables.items()]
    return access_findings.sync(db, bank_id, "access", ["personal_data"], found, subject=table_ref)
