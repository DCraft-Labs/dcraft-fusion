"""Runs the jobs that copy query history into ``warehouse_queries``.

They start by hand or by the schedule of a login. The jobs wait in ``platform_jobs`` like every
other, but the control plane runs them itself: the warehouse logins are here. A copy that dies
loses its lease, and another takes over. Storing a query twice changes nothing, so a retry starts from the beginning.
"""
from __future__ import annotations

import asyncio
import hashlib
import hmac
import logging
import os
import socket
import time
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import FastAPI
from sqlalchemy import func, or_
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.config import settings
from app.database import SessionLocal
from app.models.cost_watch import CostLogin
from app.models.platform import ModuleSetting, PlatformJob, WarehouseQuery
from app.models.source_destination import Destination
from app.services.platform import cost_guard, cost_idle, cost_policyd, cost_sources, cost_teams, cost_waste, evidence, jobs
from app.services.platform.cost_alerts import close_alert, raise_alert
from app.services.platform.cost_client import PastQuery, SourceError

logger = logging.getLogger(__name__)

KIND = "cost_import"
FIRST_DAYS = 30  # read by the first scheduled import
AGAIN = timedelta(days=2)  # read again by the next ones: costs arrive late
LATE = timedelta(hours=1)
SCHEDULE_EVERY_SECONDS = 30
BUDGETS_EVERY_SECONDS = 600
LEASE_SECONDS = 900  # longer than one page can take
EVERY_SECONDS = 15
WORKER = f"control-plane:{socket.gethostname()}:{os.getpid()}"[:255]


def _text_hash(exact: str) -> str:
    """Keyed, because a plain hash of a short query could be guessed back to its values."""
    return hmac.new(settings.ENCRYPTION_KEY.encode(), b"cost.text:" + exact.encode(), hashlib.sha256).hexdigest()


def _store(db: Session, bank_id: Optional[UUID], engine: str, page: List[PastQuery]) -> int:
    page = list({q.external_id: q for q in page}.values())
    found = cost_policyd.analyze(bank_id, engine, [q.sql for q in page])
    rows = [dict(bank_id=bank_id, engine=engine, external_id=q.external_id[:255], started_at=q.started_at,
                 subject=(q.subject or None) and q.subject[:255], duration_ms=q.duration_ms,
                 bytes_scanned=q.bytes_scanned, units=q.units, failed=q.failed, fingerprint=f["fingerprint"],
                 sql_shape=f["shape"], text_hash=_text_hash(f["exact"]), readable=f["readable"],
                 tables=f["tables"] or [], role_name=q.role and q.role[:255], query_tag=q.tag and q.tag[:255],
                 place=q.place and q.place[:255], bytes_billed=q.bytes_billed) for q, f in zip(page, found)]
    if not rows:
        return 0
    statement = insert(WarehouseQuery).values(rows)
    new = {c: statement.excluded[c] for c in rows[0] if c not in ("bank_id", "engine", "external_id")}
    new["units"] = func.coalesce(statement.excluded.units, WarehouseQuery.units)
    done = db.execute(statement.on_conflict_do_update(
        constraint="uq_warehouse_queries", set_=new,
        where=WarehouseQuery.bank_id.is_not_distinct_from(statement.excluded.bank_id)))
    db.commit()
    return done.rowcount


def alert_key(destination_id: UUID) -> str:
    return f"import:{destination_id}"


def queue(db: Session, bank_id: Optional[UUID], destination_id: UUID, engine: str, days: int) -> Optional[PlatformJob]:
    """Returns None when an import from this login is already waiting or running."""
    return jobs.enqueue(db, module="cost", kind=KIND, bank_id=bank_id, destination_id=destination_id,
                        payload={"engine": engine, "days": days}, dedupe_key=f"{KIND}:{destination_id}:{engine}")


def queue_due() -> None:
    """Queue the scheduled imports that are due, and raise an alert where they are missing."""
    now = datetime.now(timezone.utc)
    with SessionLocal() as db:
        _forget_deleted(db)
        active = (db.query(CostLogin, Destination.destination_name)
                  .join(Destination, Destination.destination_id == CostLogin.destination_id)
                  .join(ModuleSetting, ModuleSetting.bank_id.is_not_distinct_from(CostLogin.bank_id))
                  .filter(ModuleSetting.module == "cost", ModuleSetting.enabled.is_(True),
                          Destination.is_deleted.is_(False), CostLogin.import_every_minutes.isnot(None)))
        for login, name in active.all():
            every = timedelta(minutes=login.import_every_minutes)
            destination_id, bank_id, engine = login.destination_id, login.bank_id, login.engine
            last = login.imported_at or login.created_at
            taken = (db.query(CostLogin).filter(CostLogin.destination_id == destination_id,
                                                or_(CostLogin.import_due_at.is_(None), CostLogin.import_due_at <= now))
                     .update({"import_due_at": now + every}, synchronize_session=False))
            if taken:
                days = FIRST_DAYS if login.imported_at is None else (now - last + AGAIN).days + 1
                queue(db, bank_id, destination_id, engine, min(days, 365))
            if now - last > 2 * every + LATE:
                raise_alert(db, bank_id, alert_key(destination_id), kind="cost_import_missed", severity="warning",
                            title=f"The query history of {name} is out of date",
                            message=f"The last import that worked began at {last:%Y-%m-%d %H:%M} UTC. It should run every "
                                    f"{login.import_every_minutes} minutes. Costs, budgets and team alerts miss everything "
                                    "since then. See Cost, Imports for the error.",
                            context={"destination_id": str(destination_id)})
            db.commit()


def _forget_deleted(db: Session) -> None:
    for login in (db.query(CostLogin).outerjoin(Destination, Destination.destination_id == CostLogin.destination_id)
                  .filter(or_(Destination.destination_id.is_(None), Destination.is_deleted.is_(True))).all()):
        cost_guard.switched_off(db, login)
        close_alert(db, login.bank_id, alert_key(login.destination_id), "The login was deleted")
        db.delete(login)
    db.commit()


def _run(db: Session, job: PlatformJob) -> Dict[str, Any]:
    engine, days = job.payload["engine"], int(job.payload["days"])
    target = db.query(Destination).filter(Destination.destination_id == job.destination_id,
                                          Destination.is_deleted.is_(False)).first()
    if target is None or target.bank_id != job.bank_id:
        raise SourceError("The destination no longer exists", retry=False)
    job_id, attempt, bank_id, config = job.job_id, job.attempts, job.bank_id, dict(target.connection_config)
    destination_id, started = job.destination_id, datetime.now(timezone.utc)
    since = started - timedelta(days=days)
    db.commit()  # no open transaction while the warehouse works
    stored, idle = 0, {}
    with cost_sources.connect(engine, config) as client:
        for page in client.history(since):
            stored += _store(db, bank_id, engine, page)
            jobs.renew(db, job_id, worker=WORKER, attempt=attempt, lease_seconds=LEASE_SECONDS)
        if engine in cost_sources.HAS_IDLE_TIME:
            idle = cost_idle.store(db, bank_id, destination_id, engine, client, since)
            jobs.renew(db, job_id, worker=WORKER, attempt=attempt, lease_seconds=LEASE_SECONDS)
        if client.notes:
            idle["cost_error"] = " ".join(client.notes)
    found = cost_waste.recompute(db, bank_id, engine, since)
    login = db.get(CostLogin, destination_id)
    if login is not None:
        login.imported_at, login.import_failed_at = started, None
        close_alert(db, bank_id, alert_key(destination_id), "An import worked again")
        db.commit()
    return {"engine": engine, "days": days, "queries": stored, **found, **idle}


def run_next() -> bool:
    """Run one waiting import. Returns False when there is none."""
    with SessionLocal() as db:
        job = jobs.claim(db, worker=WORKER, kinds=[KIND], lease_seconds=LEASE_SECONDS)
        if job is None:
            return False
        job_id, attempt = job.job_id, job.attempts
        result, error, retry = None, None, True
        try:
            result = _run(db, job)
        except jobs.StaleLease:
            logger.warning("Cost import %s was taken over by another worker", job_id)
            db.rollback()
            return True
        except SourceError as exc:
            error, retry = str(exc), exc.retry
        except cost_policyd.Unavailable as exc:
            error = str(exc)
        except Exception as exc:  # noqa: BLE001 - its text may quote a query, so only the type is kept
            error = f"The import failed ({type(exc).__name__})"
            logger.error("Cost import %s failed: %s", job_id, type(exc).__name__)
        db.rollback()
        try:
            done = jobs.finish(db, job_id, worker=WORKER, attempt=attempt, ok=error is None, result=result,
                               error=error, retry=retry)
            if done.status == "failed":
                _failed(db, done)
            if done.status in ("succeeded", "failed"):
                evidence.append(db, bank_id=done.bank_id, actor="service:control-plane", kind=f"job.{KIND}",
                                subject=str(job_id), body={"job_id": str(job_id), "status": done.status,
                                                           "result": done.result})
            db.commit()
        except jobs.StaleLease:
            db.rollback()
        return True


def _failed(db: Session, job: PlatformJob) -> None:
    """A scheduled import that gave up is reported at once, not only when it is overdue."""
    login = db.get(CostLogin, job.destination_id)
    if login is None or login.import_every_minutes is None:
        return
    login.import_failed_at = datetime.now(timezone.utc)
    name = db.query(Destination.destination_name).filter(Destination.destination_id == job.destination_id).scalar()
    raise_alert(db, job.bank_id, alert_key(job.destination_id), kind="cost_import_missed", severity="warning",
                title=f"The query history of {name} could not be read", message=job.error or "The import failed",
                context={"destination_id": str(job.destination_id)})


async def _loop() -> None:
    while True:
        try:
            while await asyncio.to_thread(run_next):
                pass
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - keep looking for work, for example while the database is away
            logger.error("Cost imports: could not look for work (%s)", type(exc).__name__)
        await asyncio.sleep(EVERY_SECONDS)


async def _schedule() -> None:
    """Apart from the imports, so that a long one cannot hide that others are missing."""
    budgets_at = 0.0
    while True:
        try:
            await asyncio.to_thread(queue_due)
            if time.monotonic() >= budgets_at:
                await asyncio.to_thread(cost_teams.check_all)
                budgets_at = time.monotonic() + BUDGETS_EVERY_SECONDS
        except Exception as exc:  # noqa: BLE001
            logger.error("Cost schedule: %s", type(exc).__name__)
        await asyncio.sleep(SCHEDULE_EVERY_SECONDS)


def attach(app: FastAPI) -> None:
    """Run the imports for as long as the application runs."""
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            tasks = [asyncio.create_task(_loop(), name="cost-imports"), asyncio.create_task(_schedule(), name="cost-schedule")]
            try:
                yield state
            finally:
                for task in tasks:
                    task.cancel()

    app.router.lifespan_context = lifespan
