"""Background task: drops the slots of removed sources, measures those in use, and drops the
streams of removed connections. Ends copies that are complete, and starts the planned ones. Warns
when a source is about to delete log that was not read."""
from __future__ import annotations

import asyncio
import logging
import os
import time
from concurrent.futures import ThreadPoolExecutor
from typing import Any, Callable, Dict
from uuid import UUID

from app.services.platform import (
    capture_logs as logs, capture_modes as modes, capture_slot_limit as slot_limit, capture_slots as slots, capture_streams as streams,
)

log = logging.getLogger(__name__)

TICK_S = 60
MEASURE_EVERY_S = int(os.environ.get("SLOT_CHECK_INTERVAL_S", "300"))
LEADER_KEY = "fusion:capture-slots:leader"
AT_ONCE = 4  # one server that does not answer must not hold up the others


class CaptureSlotService:
    def __init__(self, session_factory: Callable[[], Any], redis_client: Any = None) -> None:
        self._session_factory = session_factory
        self._redis = redis_client
        self._measured: Dict[UUID, float] = {}
        self._waiting: modes.Waiting = {}

    async def run(self) -> None:
        leader = None
        if self._redis is not None:
            from app.utils.leader_election import RedisLeaderElection
            leader = RedisLeaderElection(self._redis, key=LEADER_KEY, ttl=TICK_S * 3)
        while True:
            try:
                if leader is None or await leader.is_leader():
                    await asyncio.get_running_loop().run_in_executor(None, self._run_once)
            except asyncio.CancelledError:
                raise
            except Exception:
                log.exception("the replication slots could not be checked")
            await asyncio.sleep(TICK_S)

    def _run_once(self) -> None:
        for what, work in (("the streams of removed connections could not be dropped", streams.drop_removed),
                           ("connections that copy once could not be completed", lambda db: modes.complete_copied(db, self._waiting)),
                           ("planned copies could not be started", modes.start_due)):
            try:
                with self._session_factory() as db:
                    work(db)
            except Exception:
                log.exception(what)
        with self._session_factory() as db:
            slots.request_forgotten(db)
            to_drop = slots.due_for_drop(db)
            in_use, limited, with_log = slots.sources_to_measure(db), set(slot_limit.limited(db)), logs.to_measure(db)
        now = time.monotonic()
        self._measured = {s: at for s, at in self._measured.items() if s in {*in_use, *with_log}}
        to_measure = [s for s in {*in_use, *with_log} if s in limited or now - self._measured.get(s, float("-inf")) >= MEASURE_EVERY_S]
        self._measured.update({s: now for s in to_measure})
        with ThreadPoolExecutor(max_workers=AT_ONCE, thread_name_prefix="capture-slots") as pool:
            for source_id in to_drop:
                pool.submit(self._one, slots.clean_up, source_id)
            for source_id in to_measure:
                pool.submit(self._one, self._measure if source_id in in_use else logs.measure, source_id)

    @staticmethod
    def _measure(db: Any, source_id: UUID) -> None:
        slots.measure(db, source_id)
        slot_limit.enforce(db, source_id)

    def _one(self, work: Callable[[Any, UUID], None], source_id: UUID) -> None:
        try:
            with self._session_factory() as db:
                work(db, source_id)
        except Exception:
            log.exception("source %s: its replication slots could not be checked", source_id)
