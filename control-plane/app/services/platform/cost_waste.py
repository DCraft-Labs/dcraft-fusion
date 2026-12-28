"""Finds waste in imported queries and says how each saving was worked out.

A saving is only given when it follows from the history itself. Otherwise the finding is
still listed, with no amount. Two findings never claim the same dollar.

Assumption behind the two scan findings: the cost of a query is in proportion to the bytes it
reads. That is exact where the price is per byte (Athena) and rough where it is per hour.
"""
from __future__ import annotations

from collections import defaultdict
from datetime import datetime, timedelta, timezone
from statistics import median
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import case, func, text
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.models.platform import NO_BANK, LakeTableStat, ModuleSetting, WarehouseQuery

REPEAT_WITHIN = timedelta(hours=1)
WIDE_COLUMNS = 20
LARGE_BYTES = 10**9  # a smaller table is not worth a finding
ENOUGH = 5  # queries needed before their median says anything
SAMPLE = 5000
UNUSED_AFTER_DAYS = 14
TB = 1e12
TIB = 2**40  # BigQuery sells by this
NO_BANK_ID = text(f"'{NO_BANK}'::uuid")  # written out, so that it matches the unique indexes


def owned(query, model, bank_id: Optional[UUID]):
    return query.filter(model.bank_id.is_(None) if bank_id is None else model.bank_id == bank_id)


def options(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    row = owned(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "cost").first()
    return row.options if row and isinstance(row.options, dict) else {}


# Engines paid by time. The others are paid by what a query reads, BigQuery also by slots.
UNIT_PRICE = {"snowflake": "usd_per_credit", "databricks": "usd_per_dbu", "redshift": "usd_per_node_hour",
              "redshift_serverless": "usd_per_rpu_hour"}


def price_of(value: Any) -> Optional[float]:
    return float(value) if isinstance(value, (int, float)) and not isinstance(value, bool) and value >= 0 else None


def tb_of(engine: str) -> float:
    return TIB if engine == "bigquery" else TB


def _cost(row, prices: Dict[str, Any]) -> Optional[float]:
    unit = UNIT_PRICE.get(row.engine)
    if unit:
        price = price_of(prices.get(unit))
        return None if price is None or row.units is None else row.units * price
    scanned = row.bytes_scanned
    if row.engine == "bigquery":  # paid for bytes billed, or for slots when it ran in a reservation
        if row.bytes_billed is None:
            price = price_of(prices.get("usd_per_slot_hour"))
            return None if price is None or row.units is None else row.units * price
        scanned = row.bytes_billed
    price = price_of(prices.get("usd_per_tb"))
    return None if price is None or scanned is None else scanned / tb_of(row.engine) * price


class _Habits:
    """How other queries use each table: the share of columns and of partitions they read."""

    def __init__(self) -> None:
        self.columns: Dict[str, List[float]] = defaultdict(list)
        self.partitions: Dict[str, List[float]] = defaultdict(list)

    def add(self, tables: List[Dict[str, Any]]) -> None:
        for t in tables:
            if not t["sure"] or not t["table_bytes"]:
                continue
            if not t["all_columns"] and t["columns"] and len(self.columns[t["table"]]) < SAMPLE:
                self.columns[t["table"]].append(t["column_bytes"] / t["table_bytes"])
            if t["partition_filter"] and t["column_bytes"] and len(self.partitions[t["table"]]) < SAMPLE:
                self.partitions[t["table"]].append(t["bytes"] / t["column_bytes"])


def _judge(row, cost: Optional[float], previous: Optional[datetime], habits: _Habits) -> List[Dict[str, Any]]:
    if row.failed:
        return [] if cost == 0 else [
            {"kind": "failed", "saving_usd": cost, "reason": "The query failed. Saving: its whole cost."}]
    if previous is not None and row.started_at - previous <= REPEAT_WITHIN and cost != 0:
        minutes = int((row.started_at - previous).total_seconds() // 60)
        ago = "less than a minute" if minutes < 1 else "1 minute" if minutes == 1 else f"{minutes} minutes"
        return [{"kind": "repeated", "saving_usd": cost, "reason":
                 f"The same query ran {ago} earlier. Saving: its whole cost, if a result up to an hour "
                 "old is good enough."}]
    out: List[Dict[str, Any]] = []
    total = sum(t["bytes"] for t in row.tables)
    for t in row.tables:
        if not t["known"] or t["table_bytes"] < LARGE_BYTES or not total:
            continue
        left = None if cost is None else cost * t["bytes"] / total

        def finding(kind: str, what: str, shares: List[float], others: str) -> None:
            nonlocal left
            saving = None
            if len(shares) < ENOUGH:
                how = f"Saving not known: fewer than {ENOUGH} other queries to compare with."
            else:
                usual = min(median(shares), 1.0)
                how = (f"{others} read {usual:.0%} of that (median of {len(shares)}). "
                       f"Saving: {1 - usual:.0%} of {'what is left of ' if out and out[-1]['saving_usd'] else ''}"
                       "this table's part of the cost.")
                if left is not None:
                    saving = left * (1 - usual)
                    left -= saving
            out.append({"kind": kind, "saving_usd": saving, "reason": f"{what} {how}"})

        name = t["table"]
        if t["partitioned"] and not t["partition_filter"]:
            finding("full_scan", f"It read every partition of {name}.", habits.partitions[name],
                    "Queries that filter on its partitions")
        if t["all_columns"] and t["table_columns"] >= WIDE_COLUMNS:
            finding("select_star", f"SELECT * read all {t['table_columns']} columns of {name}.",
                    habits.columns[name], "Queries that name their columns")
    return out


def recompute(db: Session, bank_id: Optional[UUID], engine: str, since: datetime) -> Dict[str, int]:
    """Price the queries since that time again and look for waste in them. Commits."""
    q = WarehouseQuery
    prices = (options(db, bank_id).get("engines") or {}).get(engine) or {}
    rows = owned(db.query(q.warehouse_query_id, q.engine, q.started_at, q.units, q.bytes_scanned, q.bytes_billed, q.failed,
                          q.readable, q.text_hash, q.tables), q, bank_id).filter(q.engine == engine)
    habits = _Habits()
    for r in rows.filter(q.started_at >= since, q.readable.is_(True), q.failed.is_(False)).yield_per(1000):
        habits.add(r.tables)

    changes: List[Dict[str, Any]] = []
    found = {"priced": 0, "wasteful": 0}

    def flush() -> None:
        if changes:
            db.bulk_update_mappings(q, changes)
            changes.clear()

    last_hash, last_ok = None, None
    # One hour more, so that the first queries can be compared with the ones just before them.
    ordered = rows.filter(q.started_at >= since - REPEAT_WITHIN).order_by(q.text_hash, q.started_at)
    for r in ordered.yield_per(1000):
        if r.text_hash != last_hash:
            last_hash, last_ok = r.text_hash, None
        cost = _cost(r, prices)
        previous = last_ok if r.text_hash else None
        if not r.failed:
            last_ok = r.started_at
        if r.started_at < since:
            continue
        waste = _judge(r, cost, previous, habits)
        found["priced"] += cost is not None
        found["wasteful"] += bool(waste)
        changes.append({"warehouse_query_id": r.warehouse_query_id, "cost_usd": cost, "waste": waste,
                        "waste_usd": sum(w["saving_usd"] or 0 for w in waste)})
        if len(changes) >= 1000:
            flush()
    flush()
    db.commit()
    return found


def reprice(bank_id: Optional[UUID]) -> None:
    """New prices count for the history that is already there, not only for the next import."""
    since = datetime.now(timezone.utc) - timedelta(days=365)
    with SessionLocal() as db:
        for (engine,) in owned(db.query(WarehouseQuery.engine), WarehouseQuery, bank_id).distinct().all():
            recompute(db, bank_id, engine, since)


def report(db: Session, bank_id: Optional[UUID], days: int, limit: int = 200) -> List[Dict[str, Any]]:
    """Queries with waste, by shape, engine and user, then tables nobody reads."""
    q = WarehouseQuery
    since = datetime.now(timezone.utc) - timedelta(days=days)
    has_waste = func.jsonb_array_length(q.waste) > 0
    groups = (owned(db.query(q.fingerprint, q.engine, q.subject, func.max(q.sql_shape).label("shape"),
                             func.count().label("runs"), func.sum(q.cost_usd).label("spend"),
                             func.sum(q.waste_usd).label("saving")), q, bank_id)
              .filter(q.started_at >= since).group_by(q.fingerprint, q.engine, q.subject)
              .having(func.sum(case((has_waste, 1), else_=0)) > 0)
              .order_by(func.sum(q.waste_usd).desc(), func.count().desc()).limit(limit).all())
    out = []
    for g in groups:
        runs = (owned(db.query(q.waste, q.cost_usd), q, bank_id)
                .filter(q.started_at >= since, q.fingerprint == g.fingerprint, q.engine == g.engine,
                        q.subject.is_(None) if g.subject is None else q.subject == g.subject, has_waste)
                .order_by(q.started_at.desc()).limit(1000).all())
        count: Dict[str, int] = defaultdict(int)
        latest: Dict[str, str] = {}
        for run in runs:
            for w in run.waste:
                count[w["kind"]] += 1
                latest.setdefault(w["kind"], w["reason"])
        reasons = [f"{n} of {g.runs} runs: {latest[kind]}" for kind, n in sorted(count.items(), key=lambda c: -c[1])]
        if g.spend is None:
            reasons.append("There is no cost: no price is set for this engine, or the warehouse has not reported it yet.")
        out.append({"fingerprint": g.fingerprint, "sql_shape": g.shape, "engine": g.engine, "subject": g.subject,
                    "runs": g.runs, "spend_usd": g.spend or 0.0, "saving_usd": g.saving or 0.0, "reasons": reasons})
    out += unused_tables(db, bank_id, days)
    return sorted(out, key=lambda r: -r["saving_usd"])


def unused_tables(db: Session, bank_id: Optional[UUID], days: int) -> List[Dict[str, Any]]:
    """Lake tables no imported query has read. The saving is their storage, never a guess
    about queries, and nothing is claimed before two weeks of history are there."""
    q = WarehouseQuery
    now = datetime.now(timezone.utc)
    since = now - timedelta(days=days)
    seen = owned(db.query(func.min(q.started_at), func.max(q.started_at),
                          func.sum(case((q.readable.is_(False), 1), else_=0))), q, bank_id).filter(
        q.started_at >= since).one()
    if seen[0] is None or (seen[1] - seen[0]).days < UNUSED_AFTER_DAYS:
        return []
    covered = (seen[1] - seen[0]).days
    name = func.jsonb_array_elements(q.tables).op("->>")("table")
    used = {r[0] for r in owned(db.query(name), q, bank_id)
            .filter(q.started_at >= since).distinct()}
    engines = sorted(r[0] for r in owned(db.query(q.engine), q, bank_id).filter(q.started_at >= since).distinct())
    price = price_of(options(db, bank_id).get("storage_usd_per_tb_month"))
    out = []
    for t in owned(db.query(LakeTableStat), LakeTableStat, bank_id):
        if t.table_ref in used or not t.total_bytes or t.created_at > seen[0]:
            continue
        cost = None if price is None else t.total_bytes / TB * price * covered / 30
        reason = f"No query in {covered} days of history from {', '.join(engines)} reads this table."
        if seen[2]:
            reason += f" {seen[2]} queries could not be read completely and may use it."
        reason += (" Saving not known: no storage price is set." if cost is None else
                   f" Saving: storing {t.total_bytes / TB:.3f} TB for {covered} days at ${price:g} per TB and month.")
        out.append({"fingerprint": f"table:{t.table_ref}", "sql_shape": t.table_ref, "engine": "storage",
                    "subject": None, "runs": 0, "spend_usd": cost or 0.0, "saving_usd": cost or 0.0,
                    "reasons": [reason]})
    return out
