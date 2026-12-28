"""The jobs that erase people from one table and check it. Requests and "erase again" runs share them.

An entry of a plan is one table in one destination: erasing -> verifying -> verified or failed.
In the lake every erasure writes files again, so requests that wait for the same table share one job.
"""
from __future__ import annotations

import json
from dataclasses import dataclass
from typing import Any, Callable, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.orm import Session

from app.models.platform import Evidence, PlatformJob
from app.services.platform import evidence, jobs
from app.services.platform.privacy import owned
from app.services.platform.privacy_copies import ERASE_COPY, VERIFY_COPY
from app.services.platform.privacy_tables import LAKE

ERASE, VERIFY = "erase", "verify_erase"
ERASING = (ERASE, ERASE_COPY, VERIFY_COPY)  # a check without a list of values erases once more
JOBS = (ERASE, VERIFY, ERASE_COPY, VERIFY_COPY)
MAX_ROUNDS = 3  # erase again when the check still finds the person
MOST_TOGETHER = 100  # requests in one job
REQUESTS, RUN = "erasure_request_ids", "erase_again_run_id"


@dataclass(frozen=True)
class Subject:
    """Who the jobs work for. ``payload_key`` is REQUESTS, whose jobs can be shared, or RUN."""

    id: UUID
    bank_id: Optional[UUID]
    payload_key: str


def entry_key(job: PlatformJob) -> str:
    """The entry of the plan that a job works on."""
    return f"{job.destination_id}:{job.table_ref}" + (f"#{job.payload['by']}" if job.payload.get("by") else "")


def request_ids(job: PlatformJob) -> List[str]:
    if REQUESTS in job.payload:
        return list(job.payload[REQUESTS])
    return [job.payload["erasure_request_id"]] if job.payload.get("erasure_request_id") else []  # queued before version 2


def _share(db: Session, subject: Subject, entry: Dict[str, Any], work: str) -> Optional[PlatformJob]:
    """A job for the same table that nobody has started yet. The lock keeps workers from claiming it meanwhile."""
    job = (owned(db.query(PlatformJob), PlatformJob, subject.bank_id)
           .filter(PlatformJob.kind == work, PlatformJob.table_ref == entry["table_ref"], PlatformJob.destination_id == UUID(entry["destination_id"]),
                   PlatformJob.status == "queued", PlatformJob.payload.has_key(REQUESTS), ~PlatformJob.payload.has_key("alone"),
                   func.jsonb_array_length(PlatformJob.payload[REQUESTS]) < MOST_TOGETHER,
                   func.coalesce(PlatformJob.payload["by"].astext, "") == entry.get("by", ""))
           .order_by(PlatformJob.created_at.desc()).populate_existing().with_for_update(skip_locked=True).first())
    if job is not None and str(subject.id) not in job.payload[REQUESTS]:
        job.payload = {**job.payload, REQUESTS: [*job.payload[REQUESTS], str(subject.id)]}
    return job


def queue(db: Session, subject: Subject, entry: Dict[str, Any], kind: str) -> None:
    """``kind`` is the step, ERASE or VERIFY. Outside the lake another service does it."""
    lake = entry.get("engine", LAKE) == LAKE
    work = kind if lake else {ERASE: ERASE_COPY, VERIFY: VERIFY_COPY}[kind]
    shared = lake and subject.payload_key == REQUESTS and not entry.get("alone")
    job = _share(db, subject, entry, work) if shared else None
    if job is None:
        payload: Dict[str, Any] = {RUN: str(subject.id)} if subject.payload_key == RUN else {REQUESTS: [str(subject.id)]}
        if not shared:
            payload["alone"] = True
        if entry.get("by"):  # see privacy_sealed: this one looks into the hash column
            payload["by"] = entry["by"]
        dedupe_key = f"{work}:{subject.id}:{entry['destination_id']}:{entry['table_ref']}" + (f":{entry['by']}" if entry.get("by") else "")
        job = jobs.enqueue(db, module="privacy", kind=work, bank_id=subject.bank_id, table_ref=entry["table_ref"],
                           destination_id=UUID(entry["destination_id"]), priority=10, payload=payload, dedupe_key=dedupe_key)
        if job is None:  # already queued by an earlier round
            job = (db.query(PlatformJob).filter(PlatformJob.dedupe_key == dedupe_key, PlatformJob.status.in_(("queued", "running"))).one())
    entry[f"{kind}_job"] = str(job.job_id)
    if str(job.job_id) not in entry.setdefault("jobs", []):
        entry["jobs"] = [*entry["jobs"], str(job.job_id)]
    entry["status"] = "erasing" if kind == ERASE else "verifying"


def _rows_removed(db: Session, subject: Subject, job: PlatformJob) -> int:
    """From the entries the worker writes right after each commit: a restarted job reports only its last attempt."""
    total = 0
    for (body,) in db.query(Evidence.body).filter(
            Evidence.chain_id == evidence.chain_of(subject.bank_id), Evidence.kind == "erasure", Evidence.subject == str(subject.id)):
        facts = json.loads(body)
        if facts.get("action") == "rows_removed" and facts.get("job_id") == str(job.job_id):
            total += int(facts.get("rows", 0))
    result = job.result or {}
    own = result["requests"].get(str(subject.id), 0) if "requests" in result else result.get("rows_removed", 0)
    return max(total, int(own))


def collect(db: Session, subject: Subject, entry: Dict[str, Any], on_erased: Callable[[Dict[str, Any], Any], None]) -> None:
    """Move one table on when its current job has ended."""
    kind = {"erasing": ERASE, "verifying": VERIFY}.get(entry["status"])
    if kind is None:
        return
    job = db.get(PlatformJob, UUID(entry[f"{kind}_job"]))
    if job is None or job.status in ("failed", "cancelled"):
        if job is not None and kind == ERASE:  # it may have removed rows before it failed
            entry["rows"] = entry.get("rows", 0) + _rows_removed(db, subject, job)
        if job is not None and job.status == "failed" and len(request_ids(job)) > 1:
            entry["alone"] = True  # the trouble may be with somebody else in it
            queue(db, subject, entry, kind)
            return
        entry.update(status="failed", error=(job.error if job else None) or "The job was cancelled")
        return
    if job.status != "succeeded":
        return
    result = job.result or {}
    if "requests" in result and str(subject.id) not in result["requests"]:
        entry.update(status="failed", error="Nothing was done here, because a legal hold applied or the request had changed when the job started")
        return
    if job.kind == VERIFY_COPY:  # its check may have been a second erasure
        entry["rows"] = entry.get("rows", 0) + _rows_removed(db, subject, job)
    if kind == ERASE:
        entry["round"] = entry.get("round", 0) + 1
        entry["rows"] = entry.get("rows", 0) + _rows_removed(db, subject, job)
        entry["erased_at"] = job.finished_at.isoformat()
        on_erased(entry, result.get("position"))
        queue(db, subject, entry, VERIFY)
    elif result.get("found", 1) == 0:
        entry.update(status="verified", verified_at=job.finished_at.isoformat(), error=None,
                     check={k: v for k, v in result.items() if k != "requests"})
    elif entry["round"] < MAX_ROUNDS:
        queue(db, subject, entry, ERASE)
    else:
        entry.update(status="failed", error=f"The person was still found after {MAX_ROUNDS} attempts")
