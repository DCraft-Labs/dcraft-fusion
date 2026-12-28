"""Looks every minute whether the lineage of a table or the state of a contract changed."""
from __future__ import annotations

import asyncio
import logging
from contextlib import asynccontextmanager
from typing import Any, Callable, List, Optional
from uuid import UUID

from fastapi import FastAPI
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.models.platform import ColumnTag
from app.services.platform import access_findings, contracts_watch, lineage_search, lineage_versions
from app.services.platform.access_findings import Found
from app.utils.single_run import only_one

logger = logging.getLogger(__name__)
EVERY_SECONDS = 60
LOCK = "fusion:lineage"
UNTAGGED = "untagged_copy"


def untagged_findings(db: Session, bank_id: Optional[UUID]) -> None:
    """One finding per table with untagged columns that hold what a tagged column holds."""
    by_table: dict = {}
    for u in lineage_search.untagged(lineage_versions.current(db, bank_id), lineage_search.tags(db, bank_id)):
        by_table.setdefault(u.table_ref, []).append(u)
    found = [Found(kind=UNTAGGED, subject=ref, severity=lineage_search.severity(rows),
                   title=f"{ref} has {len(rows)} column{'s' * (len(rows) != 1)} without a tag, made from tagged ones",
                   detail={"columns": access_findings.shorten([{"column": r.column, "comes_from": r.comes_from, "tags": r.tags, "how": r.how} for r in rows])})
             for ref, rows in by_table.items()]
    access_findings.sync(db, bank_id, "access", [UNTAGGED], found)
    db.commit()


def every_tagged_bank(db: Session) -> None:
    from app.models.platform import Finding
    banks = {b for (b,) in db.query(ColumnTag.bank_id).distinct()}
    banks |= {b for (b,) in db.query(Finding.bank_id).filter(Finding.kind == UNTAGGED, Finding.status == "open").distinct()}
    for bank_id in banks:
        untagged_findings(db, bank_id)


TASKS: List[Callable[[Session], Any]] = [lineage_versions.refresh, every_tagged_bank, contracts_watch.tick]


def tick() -> None:
    with only_one(LOCK) as mine:
        if not mine:
            return
        for task in TASKS:
            with SessionLocal() as db:
                try:
                    task(db)
                except Exception as exc:  # noqa: BLE001 - the other work must go on; its text may hold settings
                    db.rollback()
                    logger.error("%s failed: %s", task.__name__, type(exc).__name__)


async def _loop() -> None:
    while True:
        try:
            await asyncio.to_thread(tick)
        except Exception as exc:  # noqa: BLE001 - try again later, for example while the database is away
            logger.error("Lineage and contracts: could not look for changes (%s)", type(exc).__name__)
        await asyncio.sleep(EVERY_SECONDS)


def attach(app: FastAPI) -> None:
    """Run the tasks for as long as the application runs."""
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="lineage-schedule")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
