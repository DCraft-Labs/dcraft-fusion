"""Which queries of a paid warehouse could run on DuckDB or Trino, because they only read lake
tables. It only suggests. Nobody has run the queries there, and the screen says so."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from statistics import median
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.orm import Session

from app.models.platform import WarehouseQuery
from app.services.platform.cost_limits import size
from app.services.platform.cost_waste import TB, options, owned, price_of

ONE_MACHINE = 10 * 10**9  # bytes read by the largest run that we suggest for DuckDB, which is one process
RUNS = 200  # newest runs looked at per query
FROM = ("snowflake", "databricks", "bigquery", "redshift", "redshift_serverless", "trino")


def suggestions(db: Session, bank_id: Optional[UUID], days: int, limit: int = 50) -> List[Dict[str, Any]]:
    q, since = WarehouseQuery, datetime.now(timezone.utc) - timedelta(days=days)
    prices = options(db, bank_id).get("engines") or {}
    only = (q.started_at >= since, q.engine.in_(FROM), q.readable.is_(True), q.failed.is_(False),
            func.jsonb_array_length(q.tables) > 0, func.lower(func.ltrim(q.sql_shape)).op("~")(r"^\(*\s*(select|with)\y"))
    groups = (owned(db.query(q.fingerprint, q.engine, func.max(q.sql_shape).label("shape"), func.count().label("runs"),
                             func.sum(q.cost_usd).label("spend"), func.count(q.cost_usd).label("priced")), q, bank_id)
              .filter(*only).group_by(q.fingerprint, q.engine)
              .order_by(func.sum(q.cost_usd).desc().nullslast(), func.count().desc()).limit(500))
    out: List[Dict[str, Any]] = []
    for g in groups.all():
        runs = (owned(db.query(q.tables, q.bytes_scanned, q.duration_ms), q, bank_id)
                .filter(*only, q.fingerprint == g.fingerprint, q.engine == g.engine)
                .order_by(q.started_at.desc()).limit(RUNS).all())
        if not all(t["known"] for r in runs for t in r.tables):
            continue
        reads = [sum(t["bytes"] for t in r.tables) for r in runs]
        target = "duckdb" if max(reads) <= ONE_MACHINE else "trino"
        if target == g.engine:
            continue
        price = price_of((prices.get(target) or {}).get("usd_per_tb"))
        there = None if price is None else sum(reads) / len(reads) * g.runs / TB * price
        spend = float(g.spend) if g.spend is not None else None
        if there is not None and spend is not None and there >= spend:
            continue  # not cheaper
        measured = [r.bytes_scanned for r in runs if r.bytes_scanned is not None]
        took = [r.duration_ms for r in runs if r.duration_ms is not None]
        basis = [f"All its tables are in the lake: {', '.join(sorted({t['table'] for r in runs for t in r.tables}))}.",
                 f"It would read about {size(int(sum(reads) / len(reads)))} per run there, at most {size(max(reads))} "
                 f"({len(runs)} {'run' if len(runs) == 1 else 'runs'}, by the measured size of the tables)."]
        if measured:
            basis.append(f"Here it read {size(int(median(measured)))} per run (median).")
        if g.priced < g.runs:
            basis.append(f"The cost here is known for {g.priced} of {g.runs} runs.")
        if there is None:
            basis.append(f"The cost there is not known: no price per TB is set for {target}.")
        out.append({"fingerprint": g.fingerprint, "sql_shape": g.shape, "engine": g.engine, "suggested": target,
                    "runs": g.runs, "spend_usd": spend, "there_usd": there,
                    "saving_usd": None if there is None or spend is None else spend - there,
                    "median_seconds": median(took) / 1000 if took else None, "basis": basis})
        if len(out) >= limit:
            break
    return sorted(out, key=lambda r: (-(r["saving_usd"] or 0), -(r["spend_usd"] or 0)))
