"""Looks at the running queries of a warehouse every few seconds and stops those over a limit.

This is for queries that go to the warehouse directly, past the SQL gateway. It cannot refuse a
query before it starts: every query runs until the next look, and so costs something. Nothing is
watched or stopped until a person switches it on for a login.

Any copy of the control plane may do a look; ``cost_logins.look_at`` says whose turn it is.
"""
from __future__ import annotations

import asyncio
import logging
from concurrent.futures import ThreadPoolExecutor
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Set
from uuid import UUID

from fastapi import FastAPI
from sqlalchemy import func, or_
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.models.cost_watch import CostLogin, CostStop
from app.models.platform import ModuleSetting, WarehouseQuery
from app.models.source_destination import Destination
from app.services.platform import cost_idle, cost_limits, cost_policyd, cost_sources, evidence
from app.services.platform.cost_alerts import close_alert, raise_alert
from app.services.platform.cost_client import Client, RunningQuery, SourceError
from app.services.platform.cost_waste import options, owned

logger = logging.getLogger(__name__)

TICK_SECONDS = 2
TURN = timedelta(minutes=10)  # a look that takes longer was lost with its copy
GRACE = timedelta(seconds=60)  # a warehouse needs some time to stop a query
BLIND_AFTER = timedelta(minutes=5)
OPEN = ("over", "asked", "not_stopped")
ACTOR = "service:control-plane"


def blind_key(destination_id: UUID) -> str:
    return f"guard:{destination_id}"


def known_for(db: Session, login: CostLogin, limits: cost_limits.Limits) -> cost_limits.Known:
    known = cost_limits.Known(prices=(options(db, login.bank_id).get("engines") or {}).get(login.engine) or {})
    if login.engine == "databricks":
        known.units_per_hour = cost_idle.units_per_hour(db, login.destination_id)
    if limits.daily_usd_per_user is not None:
        q, midnight = WarehouseQuery, datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)
        known.spent_today = {who: float(usd) for who, usd in owned(db.query(q.subject, func.sum(q.cost_usd)), q, login.bank_id)
                             .filter(q.engine == login.engine, q.started_at >= midnight, q.subject.isnot(None),
                                     q.cost_usd.isnot(None)).group_by(q.subject)}
    return known


def _shapes(login: CostLogin, queries: List[RunningQuery]) -> Dict[str, Optional[str]]:
    try:
        found = cost_policyd.analyze(login.bank_id, login.engine, [q.sql for q in queries])
    except cost_policyd.Unavailable:
        return {}  # the text is only shown; without policyd its values could not be removed
    return {q.external_id: f["shape"] for q, f in zip(queries, found)}


def look(db: Session, login: CostLogin, client: Client) -> Dict[str, int]:
    """One look at one login. Commits. Raises SourceError when the warehouse cannot be read."""
    limits = cost_limits.Limits(**login.guard_limits)
    known = known_for(db, login, limits)
    destination_id, bank_id, engine, enforce = login.destination_id, login.bank_id, login.engine, login.guard_mode == "enforce"
    db.commit()  # no open transaction while the warehouse answers
    running = client.running()
    now = datetime.now(timezone.utc)
    rows = {r.external_id: r for r in db.query(CostStop).filter(CostStop.destination_id == destination_id,
                                                               CostStop.state.in_(OPEN))}
    for gone in set(rows) - {q.external_id for q in running}:
        row = rows.pop(gone)
        row.state, row.ended_at = "stopped" if row.state == "asked" else "ended", now
        if row.state == "stopped":
            _note(db, bank_id, "cost_query_stopped", row, {})
    db.commit()

    found = []
    crowd = cost_limits.crowd(running)
    for q in running:
        usd = cost_limits.cost_so_far(engine, q, known, crowd[q.place])
        reason = cost_limits.over(q, limits, usd, known)
        if reason:
            found.append((q, usd, reason))
    shapes = _shapes(login, [q for q, _, _ in found if q.external_id not in rows])

    count = {"running": len(running), "over": len(found), "asked": 0, "failed": 0}
    for q, usd, reason in found:
        row = rows.get(q.external_id)
        spared = cost_limits.spared(q, limits)
        stop = enforce and spared is None
        if row is None:
            put = insert(CostStop).values(
                bank_id=bank_id, destination_id=destination_id, engine=engine, external_id=q.external_id[:255],
                subject=q.subject and q.subject[:255], place=q.place and q.place[:255], sql_shape=shapes.get(q.external_id),
                mode=login.guard_mode, state="over", reason=reason if spared is None or not enforce else f"{reason} {spared}",
                started_at=q.started_at, found_at=now, running_ms=q.running_ms, bytes_scanned=q.bytes_scanned,
                estimated_usd=usd).on_conflict_do_nothing(constraint="uq_cost_stops").returning(CostStop.cost_stop_id)
            made = db.execute(put).scalar()
            if made is None:  # another copy was faster, or the query was closed before
                db.commit()
                continue
            row = db.get(CostStop, made)
            if not stop:
                _note(db, bank_id, "cost_query_over_limit", row, {"stopped": False})
        row.running_ms, row.bytes_scanned, row.estimated_usd = q.running_ms, q.bytes_scanned, usd
        if row.state == "asked" and now - row.asked_at > GRACE:
            row.state = "not_stopped"
            row.error = f"The warehouse took the request, but the query still ran {int((now - row.asked_at).total_seconds())} seconds later."
        elif row.state == "over" and stop:
            row.state, row.mode, row.asked_at, row.reason = "asked", "enforce", now, reason
            db.commit()  # first remember, then ask: a crash in between must not hide a stop
            try:
                client.cancel(q, f"Stopped by a cost limit. {reason} Filter on a partition, or read fewer columns.")
                row.error = None
                count["asked"] += 1
                _note(db, bank_id, "cost_query_stop", row, {"minutes": round(q.running_ms / 60_000, 1),
                                                            "bytes": q.bytes_scanned, "estimated_usd": usd})
            except SourceError as exc:
                row.state, row.error = "over" if exc.retry else "not_stopped", str(exc)
        if row.state == "not_stopped":
            count["failed"] += 1
        db.commit()
    return count


def _note(db: Session, bank_id: Optional[UUID], kind: str, row: CostStop, more: Dict[str, Any]) -> None:
    """The user is left out, because evidence cannot be erased. The query ID leads to them."""
    evidence.append(db, bank_id=bank_id, actor=ACTOR, kind=kind, subject=f"{row.engine}:{row.external_id}"[:512],
                    body={"destination_id": str(row.destination_id), "mode": row.mode, "reason": row.reason, **more})


def _tell(db: Session, login: CostLogin, name: str, count: Dict[str, int]) -> None:
    day = datetime.now(timezone.utc).date()
    context = {"destination_id": str(login.destination_id)}
    if count["asked"]:
        total = db.query(func.count()).select_from(CostStop).filter(
            CostStop.destination_id == login.destination_id, CostStop.asked_at >= datetime.combine(day, datetime.min.time(), timezone.utc)).scalar()
        raise_alert(db, login.bank_id, f"stops:{login.destination_id}:{day}", once=True, kind="cost_query_stopped", severity="warning",
                    title=f"Queries over a cost limit were stopped on {name}",
                    message=f"{total} so far on {day} (UTC). Cost, Running queries shows which ones and why.", context=context)
    if count["failed"]:
        raise_alert(db, login.bank_id, f"not-stopped:{login.destination_id}:{day}", once=True, kind="cost_query_not_stopped",
                    severity="error", title=f"A query over a cost limit could not be stopped on {name}",
                    message="It still runs and costs money. Stop it in the warehouse itself. Cost, Running queries shows the "
                            "query and the error. The login may lack the right to stop queries of others.", context=context)


def switched_off(db: Session, login: CostLogin) -> None:
    """Nobody looks any more, so nothing may stay open. In the caller's transaction."""
    now = datetime.now(timezone.utc)
    for row in db.query(CostStop).filter(CostStop.destination_id == login.destination_id, CostStop.state.in_(OPEN)):
        if row.state == "asked":
            row.state, row.error = "not_stopped", "Watching was switched off before we saw whether the query stopped."
        elif row.state == "over":
            row.state = "ended"
        row.ended_at = now
    close_alert(db, login.bank_id, blind_key(login.destination_id), "Watching was switched off")


def turn(destination_id: UUID) -> None:
    """Look once, if it is still our turn, and keep what came of it."""
    with SessionLocal() as db:
        now = datetime.now(timezone.utc)
        taken = (db.query(CostLogin).filter(CostLogin.destination_id == destination_id, CostLogin.guard_mode != "off",
                                            or_(CostLogin.look_at.is_(None), CostLogin.look_at <= now))
                 .update({"look_at": now + TURN}, synchronize_session=False))
        db.commit()
        if not taken:
            return
        login, target = db.get(CostLogin, destination_id), db.get(Destination, destination_id)
        name, error, count = target.destination_name, None, {}
        try:
            with cost_sources.connect(login.engine, dict(target.connection_config)) as client:
                count = look(db, login, client)
        except SourceError as exc:
            error = str(exc)
        except Exception as exc:  # noqa: BLE001 - its text may quote a query, so only the type is kept
            error = f"The look failed ({type(exc).__name__})"
            logger.error("Cost guard: look at %s failed: %s", destination_id, type(exc).__name__)
        db.rollback()
        login = db.get(CostLogin, destination_id)
        if login is None:
            return
        done = datetime.now(timezone.utc)
        login.look_at = max(now + timedelta(seconds=login.guard_every_seconds), done)
        login.look_error = error
        if error is None:
            login.looked_at, login.look_failed_since = done, None
            close_alert(db, login.bank_id, blind_key(destination_id), "The running queries can be read again")
            _tell(db, login, name, count)
        else:
            login.look_failed_since = login.look_failed_since or now
            if done - login.look_failed_since >= BLIND_AFTER:
                raise_alert(db, login.bank_id, blind_key(destination_id), kind="cost_guard_blind", severity="error",
                            title=f"Running queries on {name} are not watched",
                            message=f"{error}. No query is stopped there since {login.look_failed_since:%Y-%m-%d %H:%M} UTC.",
                            context={"destination_id": str(destination_id)})
        db.commit()


def due() -> List[UUID]:
    with SessionLocal() as db:
        return [i for (i,) in db.query(CostLogin.destination_id)
                .join(Destination, Destination.destination_id == CostLogin.destination_id)
                .join(ModuleSetting, ModuleSetting.bank_id.is_not_distinct_from(CostLogin.bank_id))
                .filter(ModuleSetting.module == "cost", ModuleSetting.enabled.is_(True), Destination.is_deleted.is_(False),
                        CostLogin.guard_mode != "off",
                        or_(CostLogin.look_at.is_(None), CostLogin.look_at <= datetime.now(timezone.utc)))]


async def _loop() -> None:
    loop, busy = asyncio.get_running_loop(), set()  # type: ignore[var-annotated]
    pool = ThreadPoolExecutor(8, thread_name_prefix="cost-guard")  # a slow warehouse must not hold up the others

    async def one(destination_id: UUID) -> None:
        try:
            await loop.run_in_executor(pool, turn, destination_id)
        except Exception as exc:  # noqa: BLE001 - for example while the database is away
            logger.error("Cost guard: %s", type(exc).__name__)
        finally:
            busy.discard(destination_id)

    tasks: Set[asyncio.Task] = set()
    try:
        while True:
            try:
                for destination_id in await asyncio.to_thread(due):
                    if destination_id not in busy:
                        busy.add(destination_id)
                        task = asyncio.create_task(one(destination_id))
                        tasks.add(task)
                        task.add_done_callback(tasks.discard)
            except Exception as exc:  # noqa: BLE001
                logger.error("Cost guard: could not see what is due (%s)", type(exc).__name__)
            await asyncio.sleep(TICK_SECONDS)
    finally:
        pool.shutdown(wait=False, cancel_futures=True)


def attach(app: FastAPI) -> None:
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="cost-guard")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
