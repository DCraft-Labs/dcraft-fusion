"""Moves an erasure request from approval to its end.

requested -> approved -> (blocked_by_hold) -> running -> verifying -> completed or failed

``advance`` does whatever can be done now and is safe to call at any time: ``lakeops`` calls
it every few seconds for all open requests. The order that matters:

1. Holds are checked again.
2. The suppression rows are written, so no load can bring the person back.
3. We wait until no sink can still be working from an older list.
4. The person is taken out of the messages the sinks set aside (dead letters).
5. Only then are ``erase`` jobs queued, and after each one a ``verify_erase`` job.
6. The dead letters are gone through once more before the request closes.
"""
from __future__ import annotations

import bisect
import copy
import logging
import time
from datetime import datetime, timedelta
from typing import Any, Dict, Iterable, List, Optional
from uuid import UUID

from cryptography.fernet import InvalidToken
from redis.exceptions import RedisError
from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest
from app.services.platform import evidence, privacy, privacy_directory, privacy_letters, privacy_outside, privacy_places, privacy_sealed, privacy_searches
from app.services.platform.privacy_models import RequestFacts
from app.services.platform.privacy_steps import ERASE, Subject, collect, queue
from app.services.platform.privacy_suppress import ERASE_AFTER, let_in_again, record_position, suppress, unguarded
from app.services.platform.privacy_tables import LakeTable, gaps, one_survey, survey
from app.utils.crypto import decrypt_secret

log = logging.getLogger(__name__)

OPEN = ("approved", "blocked_by_hold", "running", "verifying")
SINK_PATIENCE = timedelta(minutes=30)
SYSTEM = "service:privacy"


def record(db: Session, req: ErasureRequest, actor: str, action: str, **facts: Any) -> None:
    evidence.append(db, bank_id=req.bank_id, actor=actor, kind="erasure", subject=str(req.erasure_request_id),
                    body={"action": action, **facts})


def covered_tables(db: Session, bank_id: Optional[UUID]) -> List[LakeTable]:
    return [t for _, t in sorted(survey(db, bank_id).items()) if t.covered]


def left_out(db: Session, req: ErasureRequest) -> Dict[str, Dict[str, Any]]:
    """Tables the approver left out of this request because of a hold, by name."""
    facts = db.get(RequestFacts, req.erasure_request_id)
    return {x["table_ref"]: x for x in (facts.excluded if facts else [])}


def held(db: Session, req: ErasureRequest, covered: Optional[Iterable[str]] = None) -> List[Any]:
    """Holds against this request. Tables of a started request stay relevant even if a rule changed.
    A hold on tables that the approver left out does not stop the others."""
    refs = {t.table_ref for t in covered_tables(db, req.bank_id)} if covered is None else set(covered)
    refs |= {t["table_ref"] for t in (req.plan or {}).get("tables", {}).values()}
    return privacy.active_holds(db, req.bank_id, req.person_hash, refs - set(left_out(db, req)))


def _block(db: Session, req: ErasureRequest, holds: List[Any]) -> None:
    if req.status != "blocked_by_hold":
        record(db, req, SYSTEM, "blocked", holds=[str(h.legal_hold_id) for h in holds])
    req.status = "blocked_by_hold"


def _fail(db: Session, req: ErasureRequest, reason: str) -> None:
    req.status = "failed"
    req.result = {**(req.result or {}), "failed": reason}
    record(db, req, SYSTEM, "failed", reason=reason)


def _wipe(req: ErasureRequest) -> None:
    req.person_encrypted = None
    req.closed_at = privacy.now()


def reject(db: Session, req: ErasureRequest, user_id: UUID, actor: str) -> None:
    started = bool((req.plan or {}).get("tables"))
    req.status = "rejected"
    req.result = {**(req.result or {}), "rejected_by": str(user_id)}
    _wipe(req)
    privacy_outside.cancel(db, req)
    record(db, req, actor, "rejected", already_started=started)


def _start(db: Session, req: ErasureRequest) -> bool:
    """Write the suppression rows and the plan. Also resumes a request that failed or was blocked."""
    known, out = survey(db, req.bank_id), left_out(db, req)
    tables = [t for _, t in sorted(known.items()) if t.covered and t.table_ref not in out]
    if not tables:
        _fail(db, req, "A legal hold applies to every table, so nothing can be erased" if out else
              "No table has a usable person key, so nothing can be erased")
        return False
    plan = copy.deepcopy(req.plan or {})
    old = plan.get("tables", {})
    entries: Dict[str, Dict[str, Any]] = {}
    for table in tables:
        for destination_id, (by, column) in ((d, p) for p in privacy_sealed.passes(db, req.bank_id, table) for d in table.destination_ids):
            key = f"{destination_id}:{table.table_ref}{by}"
            entry = old.get(key) or {"table_ref": table.table_ref, "destination_id": str(destination_id), "rows": 0}
            if entry.get("status") != "verified":
                entry.update(status="waiting", round=0, error=None)
            entry["person_key"], entry["engine"] = column, table.engines[destination_id]
            if by:
                entry["by"] = privacy_sealed.HASH
            entry["connections"] = sorted({str(f.connection_id) for f in table.feeds if f.destination_id == destination_id})
            entries[key] = entry
    for key, entry in old.items():  # a table that lost its person key after we started must not vanish
        if key in entries:
            continue
        if entry["table_ref"] not in out:
            entries[key] = {**entry, "status": "failed", "error": "The table can no longer be erased. Check its table rule"}
        elif entry.get("status") == "verified":  # done before the hold was placed
            entries[key] = entry
        elif entry.get("rows"):  # begun before the hold was placed, and not checked
            begun = plan.setdefault("begun_and_left_out", {})
            begun[entry["table_ref"]] = begun.get(entry["table_ref"], 0) + entry["rows"]
    let_in_again(db, req.erasure_request_id, out)
    privacy_places.ask(db, req)
    suppress(db, bank_id=req.bank_id, request_id=req.erasure_request_id, person_hash=req.person_hash,
             tables=tables, created_by=req.approved_by)
    plan["directory_people"] = plan.get("directory_people", 0) + privacy_directory.forget(db, req.bank_id, req.person_hash)
    at = privacy.now()
    plan.update(tables=entries, suppressed_at=at.isoformat(), queued=False, sweep=None, swept=[],
                not_covered=gaps(known))
    req.plan, req.status = plan, "running"
    req.result = {k: v for k, v in (req.result or {}).items() if k != "failed"}
    record(db, req, SYSTEM, "started", tables=[e["table_ref"] for e in entries.values()],
           not_covered=[t["table_ref"] for t in plan["not_covered"]], left_out=sorted(out),
           removed_from_directories=plan["directory_people"])
    return True


def _subject(req: ErasureRequest) -> Subject:
    return Subject(req.erasure_request_id, req.bank_id, "erasure_request_ids")


def _may_queue(db: Session, req: ErasureRequest, plan: Dict[str, Any]) -> bool:
    """Whether every writer already knows that this person must stay out."""
    suppressed_at = datetime.fromisoformat(plan["suppressed_at"])
    waited = privacy.now() - suppressed_at
    if waited < ERASE_AFTER:
        plan["waiting_because"] = ("every writer first has to learn that this person must stay out. "
                                   f"Erasing starts {int(ERASE_AFTER.total_seconds() // 60)} minutes after the approval")
        return False
    plan["waiting_because"] = None
    ids = {UUID(c) for e in plan["tables"].values() for c in e["connections"]}
    missing = unguarded(db, req.bank_id, ids, suppressed_at)
    plan["waiting_for"] = [str(c) for c in missing]
    if missing and waited > SINK_PATIENCE:
        _fail(db, req, "These active connections do not check the do-not-load list, so they could bring the "
                       "person back. Update or pause them, then approve again: " + ", ".join(map(str, missing)))
    return not missing


def _sweep(db: Session, req: ErasureRequest, plan: Dict[str, Any], stage: str) -> bool:
    """Clean the dead letters. False: go on at the next call, or the request has failed."""
    if stage in plan.get("swept", []):
        return True
    try:
        person = decrypt_secret(req.person_encrypted)
    except InvalidToken:
        _fail(db, req, "The person's value can no longer be decrypted")
        return False
    try:
        done = privacy_letters.sweep(db, req, plan, person)
    except RedisError as exc:  # the text could quote a message
        log.error("erasure %s: dead letters cannot be cleaned: %s", req.erasure_request_id, type(exc).__name__)
        plan["waiting_because"] = "The messages set aside in Redis cannot be reached"
        return False
    plan["waiting_because"] = None
    if done:
        plan["search_log"] = plan.get("search_log", 0) + privacy_searches.forget(db, req.bank_id, person)
        plan["swept"] = [*plan.get("swept", []), stage]
        record(db, req, SYSTEM, "dead_letters_cleaned", stage=stage, totals=plan["letters"])
    return done


def advance(db: Session, req: ErasureRequest) -> None:
    """One step, in the caller's transaction. ``req`` must be locked."""
    if req.status not in OPEN:
        return
    starting = req.status in ("approved", "blocked_by_hold")
    queued = bool((req.plan or {}).get("queued"))
    if starting or not queued:
        holds = held(db, req)
        if holds:
            _block(db, req, holds)
            return
    if starting and not _start(db, req):
        return

    plan = copy.deepcopy(req.plan)
    if not plan["queued"]:
        if not _may_queue(db, req, plan):
            req.plan = plan
            return
        if not _sweep(db, req, plan, "before"):
            req.plan = plan
            return
        for entry in plan["tables"].values():
            if entry["status"] == "waiting":
                queue(db, _subject(req), entry, ERASE)
        plan["queued"] = True
    for entry in plan["tables"].values():
        collect(db, _subject(req), entry, lambda e, position: record_position(db, req.erasure_request_id, e["table_ref"], position))
    req.plan = plan

    states = {e["status"] for e in plan["tables"].values()}
    if states & {"erasing", "waiting"}:
        req.status = "running"
    elif "verifying" in states:
        req.status = "verifying"
    elif "failed" in states:
        holds = held(db, req)  # a hold placed while we worked stops the remaining jobs
        if holds:
            _block(db, req, holds)
        else:
            _fail(db, req, "Some tables could not be erased or checked")
    else:
        holds = held(db, req)
        if holds:
            _block(db, req, holds)
            return
        req.status = "verifying"
        done = _sweep(db, req, plan, "after")
        req.plan = copy.deepcopy(plan)
        if done:
            _complete(db, req, plan)


def _complete(db: Session, req: ErasureRequest, plan: Dict[str, Any]) -> None:
    try:
        plan["keys"] = privacy_sealed.destroy(db, req, decrypt_secret(req.person_encrypted), left_out(db, req))
    except InvalidToken:
        _fail(db, req, "The person's value can no longer be decrypted")
        return
    req.plan, req.status = plan, "completed"
    _wipe(req)
    entries = plan["tables"].values()
    record(db, req, SYSTEM, "completed", rows_removed=sum(e["rows"] for e in entries),
           keys_destroyed=(plan["keys"] or {}).get("destroyed", 0),
           tables=[{"table_ref": e["table_ref"], "rows": e["rows"], "verified_at": e["verified_at"]} for e in entries],
           not_covered=[t["table_ref"] for t in plan["not_covered"]], left_out=sorted(left_out(db, req)))


def lock(db: Session, request_id: UUID, skip: bool = False) -> Optional[ErasureRequest]:
    return (db.query(ErasureRequest).filter(ErasureRequest.erasure_request_id == request_id)
            .populate_existing().with_for_update(skip_locked=skip).first())


_last: Dict[str, Any] = {"at": None}  # where the last round of this process stopped


def advance_all(db: Session, seconds: float = 12.0) -> int:
    """Advance open requests, each in its own transaction. ``lakeops`` waits 30 seconds for the answer, so
    with very many requests a round stops early and the next one goes on from there."""
    until = time.monotonic() + seconds
    ids = [i for (i,) in db.query(ErasureRequest.erasure_request_id).filter(ErasureRequest.status.in_(OPEN))
           .order_by(ErasureRequest.erasure_request_id)]
    db.commit()
    start = bisect.bisect_right(ids, _last["at"]) if _last["at"] else 0
    with one_survey():
        for request_id in ids[start:] + ids[:start]:
            _last["at"] = request_id
            try:
                req = lock(db, request_id, skip=True)
                if req is not None:
                    advance(db, req)
                db.commit()
            except Exception as exc:  # one broken request must not stop the others
                db.rollback()
                log.error("erasure %s could not advance: %s", request_id, type(exc).__name__)
            if time.monotonic() > until:  # after the work, so that every round gets at least one further
                break
    return len(ids)
