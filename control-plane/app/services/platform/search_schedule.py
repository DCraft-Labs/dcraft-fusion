"""Looks every minute what the AI search has to do by itself."""
from __future__ import annotations

import asyncio
import logging
from contextlib import asynccontextmanager
from typing import Any, Callable, List

from fastapi import FastAPI
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.services.platform import file_service_watch, search_held, search_quality
from app.utils.single_run import only_one

logger = logging.getLogger(__name__)
EVERY_SECONDS = 60
LOCK = "fusion:ai-search"
TASKS: List[Callable[[Session], Any]] = [search_quality.tick, search_held.tick, file_service_watch.tick]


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
                    logger.error("AI search: %s failed (%s)", task.__module__.rsplit(".", 1)[-1], type(exc).__name__)


async def _loop() -> None:
    while True:
        try:
            await asyncio.to_thread(tick)
        except Exception as exc:  # noqa: BLE001 - try again later, for example while the database is away
            logger.error("AI search: could not look for work (%s)", type(exc).__name__)
        await asyncio.sleep(EVERY_SECONDS)


def attach(app: FastAPI) -> None:
    """Run the tasks for as long as the application runs."""
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="search-schedule")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
