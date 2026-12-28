"""Warehouses that run without a query: what that costs, and what a shorter wait would save.

Snowflake reports the credits no query used. For Databricks they are worked out by the minute
(``cost_databricks``). Both are counted per warehouse and hour.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.cost_watch import CostPlace, CostPlaceHour
from app.models.source_destination import Destination
from app.services.platform.cost_client import Client, SourceError
from app.services.platform.cost_waste import UNIT_PRICE, options, owned, price_of

SHORTEST = {"snowflake": 60, "databricks": 600}  # seconds; a shorter wait starts the warehouse too often


def store(db: Session, bank_id: Optional[UUID], destination_id: UUID, engine: str, client: Client,
          since: datetime) -> Dict[str, Any]:
    """Commits. A login that may not read this still gets its queries imported; the job says so."""
    try:
        places, hours = client.places(), client.hours(since)
    except SourceError as exc:
        return {"idle_error": f"Idle time could not be read: {exc}"}
    now = datetime.now(timezone.utc)
    base = {"bank_id": bank_id, "destination_id": destination_id, "engine": engine}
    db.query(CostPlace).filter(CostPlace.destination_id == destination_id).delete(synchronize_session=False)
    if places:
        db.execute(insert(CostPlace).values([
            {**base, "place": p.place[:255], "name": p.name[:255], "size": p.size, "seen_at": now,
             "auto_stop_seconds": p.auto_stop_seconds} for p in {p.place: p for p in places}.values()]))
    rows = [{**base, "place": h.place[:255], "hour": h.hour, "units": h.units, "idle_units": h.idle_units}
            for h in {(h.place, h.hour): h for h in hours}.values()]
    for i in range(0, len(rows), 1000):
        put = insert(CostPlaceHour).values(rows[i:i + 1000])
        db.execute(put.on_conflict_do_update(index_elements=["destination_id", "place", "hour"], set_={
            "units": put.excluded.units, "idle_units": put.excluded.idle_units}))
    db.commit()
    return {"warehouse_hours": len(rows)}


def _advice(engine: str, name: str, wait: Optional[int], idle: Optional[float]) -> Dict[str, Any]:
    """``share`` is the part of the idle time that a shorter wait would take away."""
    best = SHORTEST[engine]
    # Idle time that is not known gives no advice, except where the warehouse never stops.
    if idle == 0 or (idle is None and wait is not None) or (wait is not None and wait <= best):
        return {"share": 0.0, "advice": None, "command": None}
    now = "never stops by itself" if wait is None else f"stops {wait // 60} minutes after its last query" if wait >= 60 \
        else f"stops {wait} seconds after its last query"
    share = 1.0 if wait is None else 1 - best / wait
    if engine == "snowflake":
        quoted = '"' + name.replace('"', '""') + '"'
        return {"share": share, "command": f"ALTER WAREHOUSE {quoted} SET AUTO_SUSPEND = {best};",
                "advice": f"It {now}. Let it stop after {best} seconds. Each new start is billed for at least 60 seconds "
                          "and begins with an empty cache."}
    return {"share": share, "command": f"SQL warehouses > {name} > Edit > Auto stop: {best // 60} minutes",
            "advice": f"It {now}. Let it stop after {best // 60} minutes. A serverless warehouse can stop even earlier."}


def report(db: Session, bank_id: Optional[UUID], days: int) -> List[Dict[str, Any]]:
    """Per warehouse, the most idle money first. A saving is the most a shorter wait can save."""
    h, since = CostPlaceHour, datetime.now(timezone.utc) - timedelta(days=days)
    engines = options(db, bank_id).get("engines") or {}
    places = {(p.destination_id, p.place): p for p in owned(db.query(CostPlace), CostPlace, bank_id)}
    logins = dict(owned(db.query(Destination.destination_id, Destination.destination_name), Destination, bank_id).all())
    out = []
    for row in (owned(db.query(h.destination_id, h.place, h.engine, func.sum(h.units).label("units"),
                               func.sum(h.idle_units).label("idle"), func.count().label("hours"),
                               func.count(h.idle_units).label("known"),
                               func.sum(h.units).filter(h.idle_units.isnot(None)).label("judged")), h, bank_id)
                .filter(h.hour >= since).group_by(h.destination_id, h.place, h.engine)):
        found = places.get((row.destination_id, row.place))
        price = price_of((engines.get(row.engine) or {}).get(UNIT_PRICE[row.engine]))
        idle = float(row.idle or 0)
        advice = _advice(row.engine, found.name, found.auto_stop_seconds, idle if row.known else None) if found else \
            {"share": 0.0, "advice": None, "command": None}
        share = advice.pop("share")
        out.append({
            "login": logins.get(row.destination_id), "engine": row.engine, "warehouse": found.name if found else row.place,
            "size": found.size if found else None, "exists": found is not None,
            "auto_stop_seconds": found.auto_stop_seconds if found else None,
            "units": float(row.units), "idle_units": idle if row.known else None,
            "idle_share": idle / float(row.judged) if row.known and row.judged else None,
            "hours_not_known": row.hours - row.known,
            "usd": None if price is None else float(row.units) * price,
            "idle_usd": None if price is None or not row.known else idle * price,
            "saving_usd": None if price is None or not row.known else idle * share * price, **advice})
    return sorted(out, key=lambda r: (-(r["idle_usd"] or 0), -(r["idle_units"] or 0)))


def units_per_hour(db: Session, destination_id: UUID) -> Dict[str, float]:
    """The most each warehouse used in one hour of the last 30 days: what a busy hour costs."""
    h = CostPlaceHour
    return {place: float(most) for place, most in db.query(h.place, func.max(h.units)).filter(
        h.destination_id == destination_id, h.hour >= datetime.now(timezone.utc) - timedelta(days=30)).group_by(h.place)}
