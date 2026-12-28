"""What is known about a lake table besides its size: columns, quiet time, waste, and a proposal for its order."""
from __future__ import annotations

import re
from collections import Counter
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import text
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.platform import NO_BANK, LakeTableStat, ModuleSetting, PlatformJob, WarehouseQuery
from app.services.platform.upkeep_models import LakeTableFacts
from app.services.platform.upkeep_retention import owned

COLD_AFTER = timedelta(days=1)
POSITION_EVERY = timedelta(hours=1)
DEFAULT_GUARD = 10_000
GB = 10**9

QUERY_DAYS = 30
QUERY_SAMPLE = 2000
FEW_QUERIES = 3
COMPARED = re.compile(r'"?([a-z_][a-z0-9_$]*)"?\s*(?:=|<|>|between\b|in\s*\(|like\b)', re.I)
CLAUSE = re.compile(r"\bwhere\b(.*?)(?=\bgroup\s+by\b|\border\s+by\b|\bhaving\b|\blimit\b|\bunion\b|$)", re.I | re.S)


def options(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    """The module's options. A value that cannot be used counts as not set."""
    row = owned(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "upkeep").first()
    return read_options((row.options if row else None) or {})


def read_options(given: Dict[str, Any]) -> Dict[str, Any]:
    price, currency, guard = given.get("price_per_gb_month"), given.get("currency"), given.get("guard_snapshots")
    good_price = isinstance(price, (int, float)) and not isinstance(price, bool) and price > 0
    good_guard = isinstance(guard, int) and not isinstance(guard, bool) and (guard == 0 or guard >= 100)
    classes = given.get("classes") if isinstance(given.get("classes"), dict) else {}
    return {"price_per_gb_month": float(price) if good_price else None,
            "classes": {name: _prices(c) for name, c in classes.items() if isinstance(c, dict)},
            "currency": currency if isinstance(currency, str) and re.fullmatch("[A-Z]{3}", currency) else "USD",
            "guard_snapshots": guard if good_guard else DEFAULT_GUARD}


def _prices(given: Dict[str, Any]) -> Dict[str, float]:
    """Of one storage class: ``store`` per GB and month, ``read`` per GB, ``move`` per 1,000 files. 0 is a price, too."""
    return {k: float(v) for k in ("store", "read", "move")
            if isinstance(v := given.get(k), (int, float)) and not isinstance(v, bool) and v >= 0}


def find(db: Session, bank_id: Optional[UUID], destination_id: Optional[UUID], table_ref: str) -> Optional[LakeTableFacts]:
    return owned(db.query(LakeTableFacts), LakeTableFacts, bank_id).filter(
        LakeTableFacts.destination_id == destination_id, LakeTableFacts.table_ref == table_ref).first()


def save(db: Session, bank_id: Optional[UUID], destination_id: UUID, table_ref: str, **values: Any) -> None:
    values["updated_at"] = datetime.now(timezone.utc)
    db.execute(insert(LakeTableFacts).values(bank_id=bank_id, destination_id=destination_id, table_ref=table_ref, **values)
               .on_conflict_do_update(index_elements=[text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), text("destination_id"),
                                                      text("table_ref")], set_=values))


def next_positions(old: List[List[Any]], sequence: int, now: datetime) -> List[List[Any]]:
    """One position an hour, back to the newest one that is a day old."""
    kept = [p for p in old if p[1] <= sequence]  # a table made anew counts from the beginning
    if not kept or now - datetime.fromisoformat(kept[-1][0]) >= POSITION_EVERY:
        kept.append([now.isoformat(), sequence])
    while len(kept) > 1 and now - datetime.fromisoformat(kept[1][0]) >= COLD_AFTER:
        kept.pop(0)
    return kept


def cold_before(positions: List[List[Any]], now: datetime) -> int:
    """The table's sequence number a day ago. 0 when that is not known."""
    old = [p[1] for p in positions if now - datetime.fromisoformat(p[0]) >= COLD_AFTER]
    return max(old, default=0)


# ── Waste ───────────────────────────────────────────────────────────────────
def merge_saving(db: Session, bank_id: Optional[UUID], destination_id: UUID, table_ref: str) -> Optional[float]:
    """The share of bytes that merging small files saved in this table's own last jobs. None when it had none."""
    results = [r or {} for (r,) in owned(db.query(PlatformJob), PlatformJob, bank_id)
               .filter(PlatformJob.kind == "compact", PlatformJob.status == "succeeded", PlatformJob.table_ref == table_ref,
                       PlatformJob.destination_id == destination_id)
               .order_by(PlatformJob.finished_at.desc()).limit(20).with_entities(PlatformJob.result)]
    read = sum(int(r.get("merged_bytes") or 0) for r in results)
    written = sum(int(r.get("into_bytes") or 0) for r in results)
    return max(0.0, 1 - written / read) if read else None


def waste(facts: Optional[LakeTableFacts], saving: Optional[float], prices: Dict[str, Any]) -> Optional[Dict[str, Any]]:
    """Bytes and, when the customer has set a price, money per month. None until the files were counted."""
    if facts is None or facts.waste_at is None:
        return None
    seen, price = facts.waste, prices["price_per_gb_month"]

    def part(size: Optional[int], files: Optional[int] = None) -> Dict[str, Any]:
        return {"bytes": size, "files": files,
                "cost_month": None if price is None or size is None else round(size / GB * price, 12)}

    small = int(seen.get("small_bytes") or 0)
    return {"measured_at": facts.waste_at, "currency": prices["currency"], "price_per_gb_month": price,
            "current": part(int(seen.get("current_bytes") or 0)),
            "old_versions": part(int(seen.get("old_bytes") or 0), seen.get("old_files")),
            "unused": part(int(seen.get("unused_bytes") or 0), seen.get("unused_files")),
            "small_files": part(0 if small == 0 else None if saving is None else int(small * saving)),
            "waiting_bytes": int(seen.get("waiting_bytes") or 0), "other_bytes": int(seen.get("other_bytes") or 0)}


# ── Order ───────────────────────────────────────────────────────────────────
def filtered_columns(shape: str) -> set:
    return {name.lower() for clause in CLAUSE.findall(shape or "") for name in COMPARED.findall(clause)}


def propose(shapes: List[str], columns: List[Dict[str, Any]], partitions: List[str], keys: List[str]) -> Optional[Dict[str, Any]]:
    usable = [c["name"] for c in columns if c.get("sortable") and c["name"] not in partitions]
    seen, filtering = Counter(), 0
    for shape in shapes:
        found = filtered_columns(shape)
        filtering += bool(found)
        seen.update(found.intersection(usable))
    often = [(name, n) for name, n in seen.most_common(2) if n >= FEW_QUERIES and n * 10 >= filtering]
    if often:
        counts = ", ".join(f"{name} in {n}" for name, n in often)
        return {"columns": [name for name, _ in often],
                "reason": f"Of {filtering} recorded queries with a filter on this table, {counts}"}
    first = next((k for k in keys if k in usable), None)
    if first:
        return {"columns": [first], "reason": "This is the table's key. There are not enough recorded queries to say more"}
    return None


def proposal(db: Session, bank_id: Optional[UUID], facts: Optional[LakeTableFacts], stat: Optional[LakeTableStat]) -> Optional[Dict[str, Any]]:
    """Which columns to sort by, from queries that read only this table: in others a name may belong to another table."""
    if facts is None or not facts.columns:
        return None
    since = datetime.now(timezone.utc) - timedelta(days=QUERY_DAYS)
    rows = (owned(db.query(WarehouseQuery.sql_shape, WarehouseQuery.tables), WarehouseQuery, bank_id)
            .filter(WarehouseQuery.readable.is_(True), WarehouseQuery.started_at >= since,
                    WarehouseQuery.tables.contains([{"table": facts.table_ref}]))
            .order_by(WarehouseQuery.started_at.desc()).limit(QUERY_SAMPLE))
    shapes = [shape for shape, tables in rows if len(tables) == 1]
    return propose(shapes, facts.columns, (stat.partition_columns if stat else None) or [], facts.key_columns)
