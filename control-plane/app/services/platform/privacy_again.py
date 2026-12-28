"""Erase everyone again who was ever erased from a table, after a restore brought old data back.

Closed requests keep only the keyed hash of the person. The jobs therefore read the person column and
compare hashes. Two people decide, as for an erasure, and people whom a legal hold protects are left out.
"""
from __future__ import annotations

import copy
import logging
from datetime import datetime, timedelta
from typing import Any, Dict, List, Optional, Set
from uuid import UUID

from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.models.platform import LegalHold, SuppressedPerson
from app.services.platform import evidence, privacy, privacy_sealed
from app.services.platform.privacy_alerts import tell
from app.services.platform.privacy_models import EraseAgainRun
from app.services.platform.privacy_steps import ERASE, RUN, Subject, collect, queue
from app.services.platform.privacy_suppress import unguarded
from app.services.platform.privacy_tables import LakeTable, gaps, survey

log = logging.getLogger(__name__)

PATIENCE = timedelta(minutes=30)
SYSTEM = "service:privacy"


def record(db: Session, run: EraseAgainRun, actor: str, action: str, **facts: Any) -> None:
    evidence.append(db, bank_id=run.bank_id, actor=actor, kind="erase_again", subject=str(run.erase_again_run_id), body={"action": action, **facts})


def erased_from(db: Session, bank_id: Optional[UUID], table_ref: str) -> Set[str]:
    """Hashes of everyone who must not be in this table."""
    return {h for (h,) in privacy.owned(db.query(SuppressedPerson.person_hash), SuppressedPerson, bank_id).filter(
        SuppressedPerson.table_ref == table_ref, SuppressedPerson.released_at.is_(None)).distinct()}


def protected(db: Session, bank_id: Optional[UUID], table_ref: str) -> Optional[Set[str]]:
    """Hashes of people a hold keeps in this table. None: everyone."""
    at, out = privacy.now(), set()
    for (person,) in privacy.owned(db.query(LegalHold.person_hash), LegalHold, bank_id).filter(
            LegalHold.released_at.is_(None), LegalHold.starts_at <= at, or_(LegalHold.ends_at.is_(None), LegalHold.ends_at > at),
            or_(LegalHold.table_ref.is_(None), LegalHold.table_ref == table_ref)):
        if person is None:
            return None
        out.add(person)
    return out


def people(db: Session, bank_id: Optional[UUID], table_ref: str) -> List[str]:
    kept = protected(db, bank_id, table_ref)
    return [] if kept is None else sorted(erased_from(db, bank_id, table_ref) - kept)


def tables_of(db: Session, run: EraseAgainRun) -> Dict[str, LakeTable]:
    out = {}
    for ref, table in sorted(survey(db, run.bank_id).items()):
        if (run.table_ref in (None, ref)) and (run.connection_id is None or any(f.connection_id == run.connection_id for f in table.feeds)):
            out[ref] = table
    return out


def _start(db: Session, run: EraseAgainRun) -> None:
    entries, not_covered, nobody = {}, [], []
    for ref, table in tables_of(db, run).items():
        gone = erased_from(db, run.bank_id, ref)
        if not gone:
            nobody.append(ref)
            continue
        not_covered += gaps({ref: table})
        if not table.covered:
            continue
        now_erased = len(people(db, run.bank_id, ref))
        for destination_id in table.destination_ids:
            if run.connection_id and not any(f.connection_id == run.connection_id and f.destination_id == destination_id for f in table.feeds):
                continue
            for by, column in privacy_sealed.passes(db, run.bank_id, table):
                entries[f"{destination_id}:{ref}{by}"] = {
                    "table_ref": ref, "destination_id": str(destination_id), "engine": table.engines[destination_id], "person_key": column,
                    "rows": 0, "round": 0, "error": None, "people": now_erased, "protected": len(gone) - now_erased,
                    "status": "waiting" if now_erased else "held", **({"by": privacy_sealed.HASH} if by else {}),
                    "connections": sorted({str(f.connection_id) for f in table.feeds if f.destination_id == destination_id})}
    run.plan = {"tables": entries, "not_covered": not_covered, "nobody_erased_from": nobody, "started_at": privacy.now().isoformat(), "queued": False}
    run.status = "running"
    record(db, run, SYSTEM, "started", tables=sorted({e["table_ref"] for e in entries.values()}), not_covered=[t["table_ref"] for t in not_covered])


def _finish(db: Session, run: EraseAgainRun, problem: Optional[str]) -> None:
    run.status, run.closed_at = "failed" if problem else "completed", privacy.now()
    run.plan = {**run.plan, "failed": problem}
    entries = run.plan["tables"].values()
    record(db, run, SYSTEM, run.status, rows_removed=sum(e["rows"] for e in entries), reason=problem,
           tables=[{"table_ref": e["table_ref"], "rows": e["rows"], "status": e["status"]} for e in entries])
    if problem:
        tell(db, bank_id=run.bank_id, kind="erase_again_failed", title="People could not be erased again", message=problem,
             context={"erase_again_run_id": str(run.erase_again_run_id)})


def advance(db: Session, run: EraseAgainRun) -> None:
    if run.status == "approved":
        _start(db, run)
    if run.status not in ("running", "verifying"):
        return
    plan = copy.deepcopy(run.plan)
    entries = plan["tables"].values()
    if not plan["queued"]:
        # A writer that does not check the list could bring the same people back while we erase.
        since = datetime.fromisoformat(plan["started_at"])
        missing = unguarded(db, run.bank_id, {UUID(c) for e in entries for c in e["connections"]}, since)
        plan["waiting_for"] = [str(c) for c in missing]
        if missing:
            run.plan = plan
            if privacy.now() - since > PATIENCE:
                _finish(db, run, "These active connections do not check the do-not-load list, so they could bring people back. "
                                 "Update or pause them, then start again: " + ", ".join(map(str, missing)))
            return
    subject = Subject(run.erase_again_run_id, run.bank_id, RUN)
    for entry in entries:
        if not plan["queued"] and entry["status"] == "waiting":
            queue(db, subject, entry, ERASE)
        collect(db, subject, entry, lambda *_: None)
    plan["queued"] = True
    run.plan = plan
    states = {e["status"] for e in entries}
    if "erasing" in states:
        run.status = "running"
    elif "verifying" in states:
        run.status = "verifying"
    elif "failed" in states or plan["not_covered"]:
        _finish(db, run, "Some tables could not be erased again or checked")
    else:
        _finish(db, run, None)


def advance_all(db: Session) -> int:
    ids = [i for (i,) in db.query(EraseAgainRun.erase_again_run_id).filter(EraseAgainRun.status.in_(("approved", "running", "verifying")))
           .order_by(EraseAgainRun.created_at)]
    db.commit()
    for run_id in ids:
        try:
            run = db.query(EraseAgainRun).filter(EraseAgainRun.erase_again_run_id == run_id).populate_existing().with_for_update(skip_locked=True).first()
            if run is not None:
                advance(db, run)
            db.commit()
        except Exception as exc:
            db.rollback()
            log.error("erase again %s could not advance: %s", run_id, type(exc).__name__)
    return len(ids)
