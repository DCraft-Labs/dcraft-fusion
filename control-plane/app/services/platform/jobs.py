"""Queue of work for the Go ``lakeops`` service.

A worker claims a job for a limited time (the lease) and renews it while working. If the
worker dies, the lease runs out and another worker takes over. ``attempt`` is the fencing
number: a late answer from an earlier attempt is refused.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import and_, exists, or_
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session, aliased

from app.models.platform import PlatformJob


class StaleLease(Exception):
    """The job now belongs to another attempt, or is already finished."""


def _now() -> datetime:
    return datetime.now(timezone.utc)


def enqueue(db: Session, *, module: str, kind: str, bank_id: Optional[UUID] = None,
            table_ref: Optional[str] = None, connection_id: Optional[UUID] = None,
            destination_id: Optional[UUID] = None, payload: Optional[Dict[str, Any]] = None,
            priority: int = 100, not_before: Optional[datetime] = None, max_attempts: int = 5,
            exclusive: bool = True, dedupe_key: Optional[str] = None, lock_as: Optional[str] = None) -> Optional[PlatformJob]:
    """Add a job in the caller's transaction. Returns None if the same job is already open.

    ``exclusive`` jobs on one table never run at the same time. ``lock_as`` names the table when a job works on a copy
    that belongs to it.
    """
    lock_key = f"{destination_id or '-'}:{lock_as or table_ref}" if exclusive and table_ref else None
    job = PlatformJob(module=module, kind=kind, bank_id=bank_id, table_ref=table_ref,
                      connection_id=connection_id, destination_id=destination_id, payload=payload or {},
                      priority=priority, not_before=not_before or _now(), max_attempts=max_attempts,
                      lock_key=lock_key, dedupe_key=dedupe_key)
    try:
        with db.begin_nested():
            db.add(job)
    except IntegrityError:
        if dedupe_key and db.query(PlatformJob.job_id).filter(
                PlatformJob.dedupe_key == dedupe_key, PlatformJob.status.in_(("queued", "running"))).first():
            return None
        raise
    return job


def claim(db: Session, *, worker: str, kinds: List[str], lease_seconds: int) -> Optional[PlatformJob]:
    """Claim the next job, or None. Commits."""
    now = _now()
    # A worker that died on its last attempt leaves a job nobody would pick up again.
    db.query(PlatformJob).filter(
        PlatformJob.status == "running", PlatformJob.lease_until < now,
        PlatformJob.attempts >= PlatformJob.max_attempts,
    ).update({"status": "failed", "finished_at": now, "error": "worker stopped responding"},
             synchronize_session=False)

    other = aliased(PlatformJob)
    table_busy = exists().where(and_(other.lock_key == PlatformJob.lock_key, other.status == "running",
                                     other.job_id != PlatformJob.job_id))
    job = (db.query(PlatformJob)
           .filter(PlatformJob.kind.in_(kinds),
                   or_(and_(PlatformJob.status == "queued", PlatformJob.not_before <= now),
                       and_(PlatformJob.status == "running", PlatformJob.lease_until < now)),
                   ~table_busy)
           .order_by(PlatformJob.priority, PlatformJob.not_before)
           .with_for_update(skip_locked=True, of=PlatformJob).first())
    if job is None:
        db.commit()
        return None
    job.status = "running"
    job.attempts += 1
    job.claimed_by = worker
    job.lease_until = now + timedelta(seconds=lease_seconds)
    try:
        db.commit()
    except IntegrityError:  # another worker took a different job on the same table first
        db.rollback()
        return None
    db.refresh(job)
    return job


def _owned(db: Session, job_id: UUID, worker: str, attempt: int) -> PlatformJob:
    job = (db.query(PlatformJob).filter(PlatformJob.job_id == job_id)
           .populate_existing().with_for_update().first())
    if job is None or job.status != "running" or job.claimed_by != worker or job.attempts != attempt:
        raise StaleLease(str(job_id))
    return job


def renew(db: Session, job_id: UUID, *, worker: str, attempt: int, lease_seconds: int) -> datetime:
    job = _owned(db, job_id, worker, attempt)
    until = job.lease_until = _now() + timedelta(seconds=lease_seconds)
    db.commit()
    return until


def finish(db: Session, job_id: UUID, *, worker: str, attempt: int, ok: bool,
           result: Optional[Dict[str, Any]] = None, error: Optional[str] = None,
           retry: bool = True) -> PlatformJob:
    """Record the outcome in the caller's transaction. A failed job waits longer before each retry."""
    job = _owned(db, job_id, worker, attempt)
    now = _now()
    job.result = result or {}
    job.error = None if ok else (error or "failed")[:4000]
    job.lease_until = None
    if ok:
        job.status, job.finished_at = "succeeded", now
    elif retry and job.attempts < job.max_attempts:
        job.status = "queued"
        job.not_before = now + timedelta(seconds=min(30 * 2 ** (job.attempts - 1), 3600))
    else:
        job.status, job.finished_at = "failed", now
    db.flush()
    return job
