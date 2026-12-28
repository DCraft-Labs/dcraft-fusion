"""Runs the alert rules, the grouping, the deliveries and the escalation in the background."""
from __future__ import annotations

import asyncio
import logging

from app.utils.single_run import only_one

log = logging.getLogger(__name__)

STARTUP_DELAY_S = 20
TICK_S = 15
LOCK = "fusion:alerts"


def run_once() -> None:
    from app.database import SessionLocal
    from app.services.alerts import buffer, cleared, defaults, deliver, escalate, group, rules

    with only_one(LOCK) as mine:
        if not mine:
            return
        for step in (defaults.ensure, buffer.watch, rules.evaluate_due, cleared.run,
                     group.run, deliver.queue_new, deliver.queue_answers,
                     escalate.run, deliver.send_due):
            db = SessionLocal()
            try:
                step(db)
            except Exception:
                db.rollback()
                log.exception("Alerts: %s.%s failed", step.__module__, step.__name__)
            finally:
                db.close()


class AlertService:
    async def run(self) -> None:
        await asyncio.sleep(STARTUP_DELAY_S)
        while True:
            try:
                await asyncio.get_running_loop().run_in_executor(None, run_once)
            except asyncio.CancelledError:
                raise
            except Exception:
                log.exception("Alerts: the round failed")
            await asyncio.sleep(TICK_S)
