"""Counts how much of this product each customer uses, and signs a report for every month.

Rows come from the writers. The lake writer publishes its changes per minute for the last hour
(``cdc-sink-go/activity.go``); each minute is added once, when it is over. Other writers add their rows to the
hash ``fusion:usage:<connection>`` (``platform-go/internal/usage``). Where a writer does neither, the report says so.

Tables, connections and seats are the most on any day. Nothing is sent: a person downloads the report.
"""
from __future__ import annotations

import asyncio
import hashlib
import json
import logging
from collections import defaultdict
from contextlib import asynccontextmanager
from datetime import date, datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

import redis
from fastapi import FastAPI
from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.config import settings
from app.database import SessionLocal
from app.models.auth import Customer, User
from app.models.connection import Connection, Stream
from app.models.platform import ModuleSetting
from app.models.usage import UsageDay, UsageReport, UsageRow, UsageState
from app.services.platform import evidence, privacy_sign
from app.services.platform.cost_alerts import close_alert, raise_alert
from app.utils.single_run import only_one

logger = logging.getLogger(__name__)
EVERY_SECONDS = 60
MINUTE = timedelta(minutes=1)
NEW = timedelta(hours=1)  # a connection this young may have had nothing to write yet
SILENT = timedelta(minutes=30)  # the lake writer keeps one hour, so there is still time
CLOSED_AFTER = timedelta(days=1)  # of the new month, for the last minutes of the old one
KEPT = timedelta(days=800)
ALERT, REPORT_ALERT = "usage", "usage_report"  # keys of alerts
SWITCHED, MADE = "usage_counting", "usage_report"  # kinds of evidence
NOTES = [
    "Rows are inserts, updates and deletes that were written to destinations, also those of first loads.",
    "minutes_without_report: times for which the lake writer reported nothing, because it was stopped or had started again. Rows written then are missing.",
    "connections_not_counted: the writer of these connections does not say how many rows it wrote. Their rows are missing.",
    "Tables, connections and seats are the most on any day of the month. A seat is an account that is not switched off.",
    "The signature shows that the report was not changed after it was made. It does not prove the numbers, because the key belongs to this installation.",
]


def _redis() -> redis.Redis:
    return redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=10)


def state(db: Session) -> UsageState:
    found = db.get(UsageState, 1)
    return found or UsageState(usage_state_id=1, is_on=False)


def switch(db: Session, on: bool, by: str) -> None:
    now = datetime.now(timezone.utc)
    if state(db).is_on == on:
        return
    row = {"is_on": on, "since": now if on else None, "counted_at": None}
    db.execute(insert(UsageState).values(usage_state_id=1, **row).on_conflict_do_update(index_elements=[UsageState.usage_state_id], set_=row))
    evidence.append(db, bank_id=None, actor=by, kind=SWITCHED, subject="installation", body={"on": on})
    if not on:
        close_alert(db, None, ALERT, "Usage counting was switched off")
    db.commit()


# ---------------------------------------------------------------- counting

def count(db: Session, now: datetime) -> bool:
    """One round. Returns False when counting is off."""
    at = state(db)
    if not at.is_on:
        return False
    all_of = db.query(Connection).filter(Connection.is_deleted.is_(False)).all()
    active = [c for c in all_of if c.status == "active"]
    counted = _rows(db, {c.connection_id: c.bank_id for c in all_of}, at.since, now)
    # Nothing is written while a connection is paused, so nothing is missing either.
    paused = [c.connection_id for c in all_of if c.status != "active"]
    for c, day in db.query(UsageRow.connection_id, func.max(UsageRow.day)).filter(
            UsageRow.connection_id.in_(paused), UsageRow.upto.isnot(None)).group_by(UsageRow.connection_id).all():
        db.query(UsageRow).filter(UsageRow.connection_id == c, UsageRow.day == day, UsageRow.upto < now - 5 * MINUTE).update(
            {"upto": now.replace(second=0, microsecond=0) - 5 * MINUTE}, synchronize_session=False)
    _days(db, active, counted, now)
    db.query(UsageState).update({"counted_at": now}, synchronize_session=False)
    close_alert(db, None, ALERT, "Usage is counted again")
    db.commit()
    return True


def _rows(db: Session, customer_of: Dict[UUID, Optional[UUID]], since: datetime, now: datetime) -> set:
    """Adds what the writers reported. Returns the connections whose writer says how many rows it wrote."""
    ids = list(customer_of)
    if not ids:
        return set()
    with _redis() as client:
        client.set("fusion:usage:on", 1, ex=600)  # the connect service and the PostgreSQL writer count only while this is there
        minutes = client.mget([f"fusion:sink:activity:{c}" for c in ids])
        pipe = client.pipeline(transaction=False)
        for c in ids:
            pipe.hgetall(f"fusion:usage:{c}")
        own = pipe.execute()
    last = dict(db.query(UsageRow.connection_id, func.max(UsageRow.upto)).filter(UsageRow.connection_id.in_(ids)).group_by(UsageRow.connection_id).all())
    counted = set()
    for c, raw, days in zip(ids, minutes, own):
        if raw:
            counted.add(c)
            for day, (rows, upto, missing) in _new_minutes(json.loads(raw), last.get(c), since).items():
                _add(db, c, day, customer_of[c], rows=rows, upto=upto, missing=missing)
        if days:
            counted.add(c)
            for day, rows in days.items():
                if date.fromisoformat(day) >= since.date():
                    _add(db, c, date.fromisoformat(day), customer_of[c], rows=int(rows), whole=True)
    return counted


def _new_minutes(activity: Dict[str, Any], upto: Optional[datetime], since: datetime) -> Dict[date, Tuple[int, datetime, int]]:
    """Per day: rows, the last minute, and how many minutes nobody reported. Only minutes that are over count."""
    end = datetime.fromisoformat(activity["updated_at"].replace("Z", "+00:00")).replace(second=0, microsecond=0)
    found = sorted((datetime.fromisoformat(m["t"].replace("Z", "+00:00")), m["inserts"] + m["updates"] + m["deletes"]) for m in activity.get("minutes") or [])
    first = max(since, upto + MINUTE) if upto else since
    found = [(t, n) for t, n in found if first <= t < end]
    out: Dict[date, Tuple[int, datetime, int]] = {}
    for t, n in found:
        rows, _, missing = out.get(t.date(), (0, t, 0))
        out[t.date()] = (rows + n, t, missing)
    if found and upto and found[0][0] - first >= MINUTE:
        day = found[0][0].date()
        rows, at, _ = out[day]
        out[day] = (rows, at, (found[0][0] - first) // MINUTE)
    return out


def _add(db: Session, connection_id: UUID, day: date, bank_id: Optional[UUID], *, rows: int, upto: Optional[datetime] = None,
         missing: int = 0, whole: bool = False) -> None:
    """``whole``: the writer gave the number of the whole day, not only what is new."""
    put = insert(UsageRow).values(connection_id=connection_id, day=day, bank_id=bank_id, rows_written=rows, upto=upto, minutes_missing=missing)
    new = put.excluded
    db.execute(put.on_conflict_do_update(index_elements=[UsageRow.connection_id, UsageRow.day], set_={
        "rows_written": func.greatest(UsageRow.rows_written, new.rows_written) if whole else UsageRow.rows_written + new.rows_written,
        "upto": func.coalesce(new.upto, UsageRow.upto), "minutes_missing": UsageRow.minutes_missing + new.minutes_missing}))


def _days(db: Session, active: List[Connection], counted: set, now: datetime) -> None:
    had: Dict[Optional[UUID], Dict[str, Any]] = defaultdict(lambda: {"connections": 0, "connections_not_counted": 0, "tables": 0, "seats": 0, "modules": set()})
    for c in active:
        had[c.bank_id]["connections"] += 1
        had[c.bank_id]["connections_not_counted"] += c.connection_id not in counted and c.created_at < now - NEW
    for bank, n in (db.query(Connection.bank_id, func.count(Stream.stream_id)).join(Stream, Stream.connection_id == Connection.connection_id)
                    .filter(Connection.is_deleted.is_(False), Connection.status == "active", Stream.is_enabled.is_(True)).group_by(Connection.bank_id)):
        had[bank]["tables"] = n
    for bank, n in db.query(User.bank_id, func.count(User.user_id)).filter(User.is_active.is_(True)).group_by(User.bank_id):
        had[bank]["seats"] = n
    for bank, module in db.query(ModuleSetting.bank_id, ModuleSetting.module).filter(ModuleSetting.enabled.is_(True)):
        had[bank]["modules"].add(module)
    earlier = {d.bank_id: d for d in db.query(UsageDay).filter(UsageDay.day == now.date())}
    for bank, has in had.items():
        row = earlier.get(bank)
        if row is None:
            db.add(UsageDay(bank_id=bank, day=now.date(), **{**has, "modules": sorted(has["modules"])}))
            continue
        for name in ("connections", "tables", "seats"):
            setattr(row, name, max(getattr(row, name), has[name]))
        row.connections_not_counted = has["connections_not_counted"]
        row.modules = sorted(has["modules"] | set(row.modules))
    db.flush()


# ---------------------------------------------------------------- reports

def customers(db: Session, month: date) -> List[Dict[str, Any]]:
    """What each customer used in a month so far."""
    after = (month + timedelta(days=32)).replace(day=1)
    names = dict(db.query(Customer.bank_id, Customer.name).all())
    out: Dict[Optional[UUID], Dict[str, Any]] = {}
    for d in db.query(UsageDay).filter(UsageDay.day >= month, UsageDay.day < after).order_by(UsageDay.day):
        row = out.setdefault(d.bank_id, {
            "customer_id": str(d.bank_id) if d.bank_id else None, "customer": names.get(d.bank_id) or ("" if d.bank_id else "No customer"),
            "rows_written": 0, "tables": 0, "connections": 0, "seats": 0, "module_days": {}, "days_counted": 0, "connections_not_counted": 0,
            "minutes_without_report": 0})
        row["days_counted"] += 1
        for name in ("connections", "connections_not_counted", "tables", "seats"):
            row[name] = max(row[name], getattr(d, name))
        for module in d.modules:
            row["module_days"][module] = row["module_days"].get(module, 0) + 1
    for bank, rows, missing in (db.query(UsageRow.bank_id, func.sum(UsageRow.rows_written), func.sum(UsageRow.minutes_missing))
                                .filter(UsageRow.day >= month, UsageRow.day < after).group_by(UsageRow.bank_id)):
        if bank in out:
            out[bank]["rows_written"], out[bank]["minutes_without_report"] = int(rows), int(missing)
    return sorted(out.values(), key=lambda r: (r["customer_id"] is None, r["customer"].lower()))


def close_month(db: Session, now: datetime) -> int:
    """Makes the reports of the month before, once. Returns how many were made."""
    month = (now.replace(day=1) - timedelta(days=1)).date().replace(day=1)
    if now < datetime(now.year, now.month, 1, tzinfo=timezone.utc) + CLOSED_AFTER:
        return 0
    if db.query(UsageReport.usage_report_id).filter(UsageReport.month == month, UsageReport.is_everyone.is_(True)).first():
        return 0
    found = customers(db, month)
    if not found:
        return 0
    for some, everyone in [(found, True)] + [([one], False) for one in found if one["customer_id"]]:
        bank_id = None if everyone else UUID(some[0]["customer_id"])
        document = _signed(db, month, some, now)
        db.add(UsageReport(bank_id=bank_id, is_everyone=everyone, month=month, document=document, created_at=now))
        evidence.append(db, bank_id=bank_id, actor="service:control-plane", kind=MADE, subject=f"{month:%Y-%m}", body={
            "customers": len(some), "sha256": hashlib.sha256(evidence.canonical(document).encode()).hexdigest()})
    close_alert(db, None, REPORT_ALERT, "The report was made")
    db.query(UsageRow).filter(UsageRow.day < (now - KEPT).date()).delete(synchronize_session=False)
    db.query(UsageDay).filter(UsageDay.day < (now - KEPT).date()).delete(synchronize_session=False)
    db.commit()
    return db.query(UsageReport).filter(UsageReport.month == month).count()


def _signed(db: Session, month: date, found: List[Dict[str, Any]], now: datetime) -> Dict[str, Any]:
    after = (month + timedelta(days=32)).replace(day=1)
    return privacy_sign.signed(db, {
        "type": "usage report", "version": 1, "month": f"{month:%Y-%m}", "days_in_month": (after - month).days,
        "created_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"), "customers": found, "notes": NOTES})


# ---------------------------------------------------------------- loop

def run_once() -> None:
    now = datetime.now(timezone.utc)
    with only_one("usage") as mine:
        if not mine:
            return
        with SessionLocal() as db:
            try:
                close_month(db, now)
            except Exception as exc:  # noqa: BLE001 - tried again in a minute; counting goes on
                db.rollback()
                logger.error("The usage report was not made (%s)", type(exc).__name__)
                raise_alert(db, None, REPORT_ALERT, kind="usage_report_missing", severity="warning", title="The usage report of last month was not made",
                            message=f"It could not be made or signed ({type(exc).__name__}). The counted numbers are kept, and it is tried again every minute.")
                db.commit()
            try:
                count(db, now)
            except Exception as exc:  # noqa: BLE001 - tried again in a minute, and told when that does not help
                db.rollback()
                logger.warning("Usage was not counted (%s)", type(exc).__name__)
                at = state(db)
                last = at.counted_at or at.since
                if at.is_on and last and now - last > SILENT:
                    raise_alert(db, None, ALERT, kind="usage_not_counted", severity="warning", title="The usage of this product is not counted",
                                message=f"The last count was at {last:%Y-%m-%d %H:%M} UTC ({type(exc).__name__}). After an hour, rows are missing in the usage report.")
                    db.commit()


async def _loop() -> None:
    while True:
        try:
            await asyncio.to_thread(run_once)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - for example while the database is away
            logger.error("Usage: %s", type(exc).__name__)
        await asyncio.sleep(EVERY_SECONDS)


def attach(app: FastAPI) -> None:
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as made:
            task = asyncio.create_task(_loop(), name="usage")
            try:
                yield made
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
