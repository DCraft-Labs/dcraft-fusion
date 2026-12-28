"""Work of access control and residency that nobody starts by hand."""
from __future__ import annotations

import asyncio
import logging
from contextlib import asynccontextmanager
from time import monotonic
from typing import Callable, Dict, List, Optional, Tuple
from uuid import UUID

from fastapi import FastAPI
from sqlalchemy import text
from sqlalchemy.orm import Session

from app.database import SessionLocal, engine
from app.models.platform import ModuleSetting
from app.services.platform import access_alerts, access_log, access_scans, access_tokens, policyd, residency_assessments, residency_gate, residency_places

logger = logging.getLogger(__name__)
LOOK_EVERY_SECONDS = 30
UNCHECKED = "residency_unchecked"
Task = Callable[[Session, Optional[UUID]], object]


def sweep_connections(db: Session, bank_id: Optional[UUID]) -> None:
    """Look at running connections. When that fails, say so instead of staying silent."""
    key = str(bank_id or "-")
    try:
        residency_gate.sweep(db, bank_id)
    except policyd.Unavailable as exc:
        db.rollback()
        access_alerts.raise_(db, UNCHECKED, key, bank_id=bank_id, severity="warning",
                             title="Running connections are not checked against the data residency rules",
                             message=f"{exc}. New connections are refused while a rule is enforced; those that run go on unchecked.")
    else:
        access_alerts.close(db, UNCHECKED, key, "The rules can be checked again")
    db.commit()


def close_settled(db: Session, bank_id: Optional[UUID]) -> None:
    access_scans.close_settled(db, bank_id)
    db.commit()


# module, seconds between two runs, what to do
TASKS: List[Tuple[str, int, Task]] = [
    ("residency", 300, residency_places.look_due),
    ("residency", 300, sweep_connections),
    ("residency", 3600, residency_assessments.look),
    ("access", 300, access_scans.queue_due),
    ("access", 300, close_settled),
    ("access", 3600, access_tokens.forget_old),
]
_last: Dict[Tuple[str, Optional[UUID]], float] = {}


def tick() -> None:
    # One copy of the control plane does the work. The lock ends with its connection.
    with engine.connect() as guard:
        if not guard.execute(text("select pg_try_advisory_lock(hashtext('access_schedule'))")).scalar():
            return
        try:
            _run_due()
        finally:
            guard.execute(text("select pg_advisory_unlock(hashtext('access_schedule'))"))


def _purge() -> None:
    """For every customer, also one that has switched the module off."""
    if monotonic() - _last.get(("purge", None), float("-inf")) < 3600:
        return
    _last["purge", None] = monotonic()
    with SessionLocal() as db:
        access_log.purge(db)


def _run_due() -> None:
    try:
        _purge()
    except Exception as exc:  # noqa: BLE001 - the other work must go on
        logger.error("Old entries of the access log were not deleted: %s", type(exc).__name__)
    with SessionLocal() as db:
        banks = [(m.module, m.bank_id) for m in db.query(ModuleSetting).filter(ModuleSetting.enabled.is_(True))]
    for module, every, task in TASKS:
        for bank_id in [b for m, b in banks if m == module]:
            key = (task.__name__, bank_id)
            if key in _last and monotonic() - _last[key] < every:
                continue
            _last[key] = monotonic()
            with SessionLocal() as db:
                try:
                    task(db, bank_id)
                except Exception as exc:  # noqa: BLE001 - its text may name a person, so only the type is kept
                    db.rollback()
                    logger.error("%s failed: %s", task.__name__, type(exc).__name__)


async def _loop() -> None:
    while True:
        try:
            await asyncio.to_thread(tick)
        except Exception as exc:  # noqa: BLE001 - try again later, for example while the database is away
            logger.error("Access and residency: could not look for work (%s)", type(exc).__name__)
        await asyncio.sleep(LOOK_EVERY_SECONDS)


def attach(app: FastAPI) -> None:
    """Run the tasks for as long as the application runs."""
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="access-schedule")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
