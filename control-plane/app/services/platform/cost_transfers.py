"""Data transfer cost: reads the bills once a day, and says which connection a charge belongs to.

A charge belongs to a connection when its tag says so, or when only that connection uses the resource, such as
the bucket it writes to. Everything else is shown without a connection, because a bill does not tell more.
"""
from __future__ import annotations

import asyncio
import logging
import re
from collections import defaultdict
from contextlib import asynccontextmanager
from datetime import date, datetime, timedelta, timezone
from typing import Any, Dict, Iterable, Iterator, List, Optional, Set, Tuple
from uuid import UUID

from fastapi import FastAPI
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.models.connection import Connection
from app.models.cost_more import CostBill, CostTransfer
from app.models.platform import ModuleSetting
from app.models.source_destination import Destination, Source
from app.services.platform import cost_bills
from app.services.platform.cost_alerts import close_alert, raise_alert
from app.services.platform.cost_bills import Charge
from app.services.platform.cost_client import SourceError
from app.services.platform.cost_waste import owned

logger = logging.getLogger(__name__)
EVERY = timedelta(days=1)
AGAIN = timedelta(hours=2)  # after a failure
LEASE = timedelta(hours=1)  # longer than reading one bill may take
LOOK_SECONDS = 30
MOST = 20_000  # different charges kept per month; the smaller ones are added up without their resource
MONTHS = 2  # the current month and the one before, whose bill still changes
KEPT = timedelta(days=400)


def alert_key(bill_id: UUID) -> str:
    return f"bill:{bill_id}"


# ---------------------------------------------------------------- reading

def read_due() -> bool:
    """Read one bill that is due. Returns False when there is none."""
    now = datetime.now(timezone.utc)
    with SessionLocal() as db:
        bill = (db.query(CostBill).join(ModuleSetting, ModuleSetting.bank_id.is_not_distinct_from(CostBill.bank_id))
                .filter(ModuleSetting.module == "cost", ModuleSetting.enabled.is_(True), CostBill.due_at <= now)
                .order_by(CostBill.due_at).with_for_update(of=CostBill, skip_locked=True).first())
        if bill is None:
            return False
        bill.due_at = lease = now + LEASE
        bill_id, bank_id, name, cloud, config, tag = bill.cost_bill_id, bill.bank_id, bill.name, bill.cloud, dict(bill.config), bill.tag
        db.commit()
        error = None
        try:
            months = _months(now.date())
            found = 0
            for month, charges in cost_bills.read(cloud, config, tag, months):
                _store(db, bill_id, bank_id, month, charges)
                found += 1
            if not found:
                raise SourceError("No bill was found there for this month or the one before. A new export can take a day to appear")
        except SourceError as exc:
            error = str(exc)
        except Exception as exc:  # noqa: BLE001 - its text may hold a line of the bill
            error = f"The bill could not be read ({type(exc).__name__})"
            logger.error("Bill %s could not be read: %s", bill_id, type(exc).__name__)
        db.rollback()
        # Somebody may have asked to read it again meanwhile, then that stands.
        db.query(CostBill).filter(CostBill.cost_bill_id == bill_id, CostBill.due_at == lease).update(
            {"due_at": now + (EVERY if error is None else AGAIN)}, synchronize_session=False)
        alive = db.query(CostBill).filter(CostBill.cost_bill_id == bill_id).update(
            {"error": error} if error else {"error": None, "read_at": now}, synchronize_session=False)
        if error and alive:
            raise_alert(db, bank_id, alert_key(bill_id), kind="cost_bill", severity="warning", title=f"The bill {name} could not be read"[:500],
                        message=f"{error}. Data transfer cost is out of date until this works.", context={"cost_bill_id": str(bill_id)})
        else:
            close_alert(db, bank_id, alert_key(bill_id), "The bill was read again")
        db.query(CostTransfer).filter(CostTransfer.cost_bill_id == bill_id, CostTransfer.day < (now - KEPT).date()).delete(synchronize_session=False)
        db.commit()
        return True


def _months(today: date) -> List[date]:
    out = [today.replace(day=1)]
    while len(out) < MONTHS:
        out.append((out[-1] - timedelta(days=1)).replace(day=1))
    return out


def _store(db: Session, bill_id: UUID, bank_id: Optional[UUID], month: date, charges: Iterator[Charge]) -> None:
    """Replaces the whole month at once: the provider corrects its bill until the month is closed."""
    sums: Dict[Tuple[Any, ...], List[Optional[float]]] = {}
    for c in charges:
        if (c.day.year, c.day.month) != (month.year, month.month):
            continue  # a correction for another month
        _add(sums, (c.day, c.kind, c.route[:255], c.service[:255], c.resource[:1024], c.tag[:255], c.currency[:10]), c.gb, c.amount)
        if len(sums) > 4 * MOST:
            sums = _smaller(sums)
    sums = _smaller(sums)
    if not db.query(CostBill.cost_bill_id).filter(CostBill.cost_bill_id == bill_id).with_for_update().first():
        raise SourceError("The bill was removed while it was read", retry=False)
    after = (month + timedelta(days=32)).replace(day=1)
    db.query(CostTransfer).filter(CostTransfer.cost_bill_id == bill_id, CostTransfer.day >= month, CostTransfer.day < after).delete(synchronize_session=False)
    db.bulk_insert_mappings(CostTransfer, [
        dict(cost_bill_id=bill_id, bank_id=bank_id, day=k[0], kind=k[1], route=k[2], service=k[3], resource=k[4], tag_value=k[5],
             currency=k[6], gb=gb, amount=amount) for k, (gb, amount) in sums.items()])
    db.commit()


def _add(sums: Dict[Tuple[Any, ...], List[Optional[float]]], key: Tuple[Any, ...], gb: Optional[float], amount: float) -> None:
    kept = sums.setdefault(key, [None, 0.0])
    kept[1] += amount
    if gb is not None:
        kept[0] = (kept[0] or 0.0) + gb


def _smaller(sums: Dict[Tuple[Any, ...], List[Optional[float]]]) -> Dict[Tuple[Any, ...], List[Optional[float]]]:
    if len(sums) <= MOST:
        return sums
    out: Dict[Tuple[Any, ...], List[Optional[float]]] = {}
    for n, (key, (gb, amount)) in enumerate(sorted(sums.items(), key=lambda s: -abs(s[1][1]))):
        _add(out, key if n < MOST else (key[0], key[1], "", key[3], "", key[5], key[6]), gb, amount)
    return out


# ---------------------------------------------------------------- which connection

_HOSTS = re.compile(r"([a-z0-9-]+)\.(?:[a-z0-9.-]+\.)?(?:rds\.amazonaws\.com(?:\.cn)?|database\.windows\.net|(?:postgres|mysql)\.database\.azure\.com)")


def _resources(config: Any) -> Set[str]:
    """Names of cloud resources in the settings of a source or destination: buckets, storage accounts, databases."""
    out: Set[str] = set()
    for key, value in (config or {}).items():
        if not isinstance(value, str) or key.endswith("_encrypted"):
            continue
        text = value.strip().lower()
        found = (re.match(r"(?:s3a?|gs)://([^/]+)", text) or re.match(r"abfss?://[^@/]+@([^./]+)\.", text) or _HOSTS.fullmatch(text)
                 or (re.fullmatch(r"([a-z0-9._-]+)", text) if key.endswith("bucket") else None))
        if found:
            out.add(found[1])
    return out


def _last(resource: str) -> str:
    """The name in arn:aws:s3:::lake, /subscriptions/…/storageAccounts/lake or projects/_/buckets/lake."""
    return re.split(r"[/:]", resource.lower().rstrip("/:"))[-1]


def _users(connections: Iterable[Any]) -> Dict[str, Set[UUID]]:
    used: Dict[str, Set[UUID]] = defaultdict(set)
    for connection_id, host, source, destination in connections:
        for name in _resources({**(source or {}), "host": host}) | _resources(destination):
            used[name].add(connection_id)
    return used


def report(db: Session, bank_id: Optional[UUID], days: int, visible: Any) -> Dict[str, Any]:
    """``visible``: a query of the connections that the person may see. Only those are named."""
    t = CostTransfer
    since = (datetime.now(timezone.utc) - timedelta(days=days)).date()
    of_all = (owned(db.query(Connection.connection_id, Source.host, Source.config, Destination.connection_config), Connection, bank_id)
              .join(Source, Source.source_id == Connection.source_id)
              .join(Destination, Destination.destination_id == Connection.destination_id).filter(Connection.is_deleted.is_(False)))
    used = _users(of_all)
    names = {c.connection_id: c.connection_name for c in visible}
    by_name: Dict[str, Optional[UUID]] = {}
    for connection_id, name in owned(db.query(Connection.connection_id, Connection.connection_name), Connection, bank_id).filter(Connection.is_deleted.is_(False)):
        by_name[str(connection_id)] = connection_id
        key = _loose(name)
        by_name[key] = None if key in by_name else connection_id  # two of one name: it cannot be told

    kinds: Dict[Tuple[str, str], List[Optional[float]]] = {}
    per: Dict[Tuple[Any, ...], Dict[str, Any]] = {}
    rows = owned(db.query(t.kind, t.route, t.service, t.resource, t.tag_value, t.currency, func.sum(t.gb), func.sum(t.amount)), t, bank_id).filter(
        t.day >= since).group_by(t.kind, t.route, t.service, t.resource, t.tag_value, t.currency)
    for kind, route, service, resource, tag, currency, gb, amount in rows:
        _add(kinds, (kind, currency), gb, amount)
        connection, basis, shared = None, None, 0
        if tag:
            connection, basis = by_name.get(tag.lower()) or by_name.get(_loose(tag)), "tag"
        if connection is None and resource:
            users = used.get(_last(resource), set())
            shared = len(users)
            connection, basis = (next(iter(users)), "resource") if shared == 1 else (None, None)
        if connection not in names:
            connection, basis = None, None
        key = (connection, basis, currency) if connection else (None, resource or service, currency)
        row = per.setdefault(key, {"connection_id": connection, "connection": names.get(connection), "basis": basis, "shared_by": shared,
                                   "resource": None if connection else resource, "service": service, "currency": currency, "kinds": {}})
        _add(row["kinds"], (kind, route), gb, amount)
    found = []
    for row in per.values():
        parts = sorted(({"kind": k[0], "route": k[1], "gb": v[0], "amount": v[1]} for k, v in row["kinds"].items()), key=lambda p: -p["amount"])
        found.append({**row, "kinds": parts[:20], "amount": sum(p["amount"] for p in parts), "gb": sum(p["gb"] or 0 for p in parts)})
    found.sort(key=lambda r: -r["amount"])
    told = [r for r in found if r["connection_id"]]
    return {"totals": [{"kind": k[0], "currency": k[1], "gb": v[0], "amount": v[1]} for k, v in sorted(kinds.items(), key=lambda i: -i[1][1])],
            "connections": told, "others": [r for r in found if not r["connection_id"]][:100]}


def _loose(name: str) -> str:
    """Labels of Google allow only small letters, digits, - and _."""
    return re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")


# ---------------------------------------------------------------- loop

async def _loop() -> None:
    while True:
        try:
            while await asyncio.to_thread(read_due):
                pass
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - go on, for example while the database is away
            logger.error("Cloud bills: %s", type(exc).__name__)
        await asyncio.sleep(LOOK_SECONDS)


def attach(app: FastAPI) -> None:
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="cost-bills")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
