"""Refreshes the access and residency findings of every customer once a day."""
from __future__ import annotations

import asyncio
import logging
import os
import socket
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone
from typing import Any, Callable, Dict

from fastapi import FastAPI
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.models.platform import ModuleSetting, PlatformJob
from app.services.platform import access_report, evidence, jobs, policyd, residency_map

logger = logging.getLogger(__name__)

KIND = "report"
WORKER = f"reports-{socket.gethostname()}-{os.getpid()}"
LOOK_EVERY_SECONDS = 60
LEASE_SECONDS = 1800
REPORTS: Dict[str, Callable[..., Dict[str, Any]]] = {
    "access": access_report.run,
    "residency": residency_map.refresh_findings,
}


def queue_due(db: Session) -> None:
    """Queue a report for every customer whose last one is a day old. Commits."""
    since = datetime.now(timezone.utc) - timedelta(days=1)
    recent = {(j.bank_id, j.module) for j in db.query(PlatformJob.bank_id, PlatformJob.module).filter(
        PlatformJob.kind == KIND, PlatformJob.created_at > since)}
    for setting in db.query(ModuleSetting).filter(ModuleSetting.module.in_(REPORTS), ModuleSetting.enabled.is_(True)):
        if (setting.bank_id, setting.module) not in recent:
            jobs.enqueue(db, module=setting.module, kind=KIND, bank_id=setting.bank_id,
                         dedupe_key=f"{KIND}:{setting.module}:{setting.bank_id or '-'}")
    db.commit()


def run_next() -> bool:
    """Run one waiting report. Returns False when there is none."""
    with SessionLocal() as db:
        job = jobs.claim(db, worker=WORKER, kinds=[KIND], lease_seconds=LEASE_SECONDS)
        if job is None:
            return False
        job_id, attempt, bank_id, module = job.job_id, job.attempts, job.bank_id, job.module
        result, error = None, None
        try:
            result = REPORTS[module](db, bank_id)
        except policyd.Unavailable as exc:
            db.rollback()
            error = str(exc)
        except Exception as exc:  # noqa: BLE001 - its text may name a person, so only the type is kept
            db.rollback()
            error = f"The report failed ({type(exc).__name__})"
            logger.error("%s report %s failed: %s", module, job_id, type(exc).__name__)
        try:
            # Same transaction as the findings: a report that was taken over leaves nothing behind.
            done = jobs.finish(db, job_id, worker=WORKER, attempt=attempt, ok=error is None, result=result, error=error)
            if done.status in ("succeeded", "failed"):
                evidence.append(db, bank_id=bank_id, actor="service:control-plane", kind=f"job.{KIND}", subject=module,
                                body={"job_id": str(job_id), "status": done.status, "result": done.result})
            db.commit()
        except jobs.StaleLease:
            db.rollback()
            logger.warning("%s report %s was taken over by another worker", module, job_id)
        return True


def _tick() -> None:
    with SessionLocal() as db:
        queue_due(db)
    while run_next():
        pass


async def _loop() -> None:
    while True:
        try:
            await asyncio.to_thread(_tick)
        except Exception as exc:  # noqa: BLE001 - try again later, for example while the database is away
            logger.error("Reports: could not look for work (%s)", type(exc).__name__)
        await asyncio.sleep(LOOK_EVERY_SECONDS)


def attach(app: FastAPI) -> None:
    """Run the reports for as long as the application runs."""
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="platform-reports")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
