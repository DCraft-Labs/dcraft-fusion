"""Decides whether a running query is over a limit of its login. No database and no network."""
from __future__ import annotations

from collections import Counter
from dataclasses import dataclass, field
from typing import Any, Dict, List, Optional

from pydantic import BaseModel, ConfigDict, Field

from app.services.platform.cost_client import RunningQuery
from app.services.platform.cost_waste import UNIT_PRICE, price_of, tb_of

COST_LIMITS = ("max_usd", "daily_usd_per_user")
PRICE_NAMES = {"usd_per_credit": "price per credit", "usd_per_dbu": "price per DBU", "usd_per_tb": "price per TB read",
               "usd_per_slot_hour": "price per slot hour", "usd_per_node_hour": "price per node hour",
               "usd_per_rpu_hour": "price per RPU hour"}


class Limits(BaseModel):
    model_config = ConfigDict(extra="forbid")
    max_minutes: Optional[float] = Field(None, gt=0, le=10_000)
    max_bytes: Optional[int] = Field(None, gt=0)
    max_usd: Optional[float] = Field(None, gt=0)
    daily_usd_per_user: Optional[float] = Field(None, gt=0)
    include_writes: bool = False  # stopping a load can leave work half done
    exempt_users: List[str] = Field(default_factory=list, max_length=500)

    def any(self) -> bool:
        return any(v is not None for v in (self.max_minutes, self.max_bytes, self.max_usd, self.daily_usd_per_user))


@dataclass
class Known:
    """What is known besides the running queries themselves."""

    prices: Dict[str, Any] = field(default_factory=dict)
    units_per_hour: Dict[str, float] = field(default_factory=dict)  # measured per warehouse
    spent_today: Dict[str, float] = field(default_factory=dict)  # per user, from the imported history


def crowd(queries: List[RunningQuery]) -> Counter:
    return Counter(q.place for q in queries)


def cost_so_far(engine: str, q: RunningQuery, known: Known, sharing: int) -> Optional[float]:
    """An estimate. Where a warehouse is paid by time, the queries running on it now share its
    price equally, which is not how they really use it."""
    if engine in UNIT_PRICE:
        price = price_of(known.prices.get(UNIT_PRICE[engine]))
        rate = q.units_per_hour or known.units_per_hour.get(q.place or "")
        return None if price is None or not rate else q.running_ms / 3_600_000 * rate * price / max(sharing, 1)
    if q.units is not None:
        price = price_of(known.prices.get("usd_per_slot_hour"))
        return None if price is None else q.units * price
    price = price_of(known.prices.get("usd_per_tb"))
    return None if price is None or q.bytes_scanned is None else q.bytes_scanned / tb_of(engine) * price


def over(q: RunningQuery, limits: Limits, usd: Optional[float], known: Known) -> Optional[str]:
    """The limit a query broke, in words for the person who ran it."""
    minutes = q.running_ms / 60_000
    if limits.max_minutes is not None and minutes > limits.max_minutes:
        ran = f"{minutes:.1f} minutes" if minutes >= 1 else f"{minutes * 60:.0f} seconds"
        return f"It has run for {ran}. The limit is {limits.max_minutes:g} minutes."
    if limits.max_bytes is not None and (q.bytes_scanned or 0) > limits.max_bytes:
        return f"It has read {size(q.bytes_scanned)} so far. The limit is {size(limits.max_bytes)}."
    if usd is None:
        return None
    if limits.max_usd is not None and usd > limits.max_usd:
        return f"It has cost about {money(usd)} so far. The limit is {money(limits.max_usd)}."
    if limits.daily_usd_per_user is not None and q.subject:
        spent = known.spent_today.get(q.subject, 0.0)
        if spent + usd > limits.daily_usd_per_user:
            return (f"It has cost about {money(usd)} so far, and {money(spent)} was used earlier today. "
                    f"The limit per person and day is {money(limits.daily_usd_per_user)}.")
    return None


def spared(q: RunningQuery, limits: Limits) -> Optional[str]:
    """Why a query over a limit is not stopped, or None."""
    if q.subject and q.subject.lower() in {u.strip().lower() for u in limits.exempt_users}:
        return "This user is on the list of people whose queries are never stopped."
    if not q.reads and not limits.include_writes:
        return "It changes data or is not a plain SELECT, so it is not stopped."
    return None


def without_effect(engine: str, limits: Limits, known: Known, places: List[str]) -> List[str]:
    """Limits that are set but cannot work, said to the person who set them."""
    out = []
    if engine == "databricks" and limits.max_bytes is not None:
        out.append("Databricks can report the bytes read late or not at all while a query runs. The limit on data may act late.")
    if engine == "bigquery" and limits.max_bytes is not None:
        out.append("BigQuery can report the bytes read only when a query ends. Use its own limit on bytes billed as well.")
    if engine.startswith("redshift") and limits.max_bytes is not None:
        out.append("Redshift reports the bytes read step by step while a query runs. The limit on data may act late.")
    if engine == "redshift_serverless" and any(getattr(limits, n) is not None for n in COST_LIMITS):
        out.append("Only a superuser may read how many RPUs are in use. With another login the limits on money do nothing.")
    if engine == "trino" and (limits.max_bytes is not None or any(getattr(limits, n) is not None for n in COST_LIMITS)):
        out.append("Trino counts the bytes read only for connectors that report them. For the others the limits on data and money do nothing; set a time limit too.")
    if not any(getattr(limits, name) is not None for name in COST_LIMITS):
        return out
    needed = {"snowflake": ["usd_per_credit"], "databricks": ["usd_per_dbu"], "trino": ["usd_per_tb"],
              "bigquery": ["usd_per_tb", "usd_per_slot_hour"], "redshift": ["usd_per_node_hour"],
              "redshift_serverless": ["usd_per_rpu_hour"]}[engine]
    missing = [PRICE_NAMES[n] for n in needed if price_of(known.prices.get(n)) is None]
    if len(missing) == len(needed):
        out.append(f"The limits on money do nothing: set the {' or the '.join(missing)} under Prices.")
    elif engine == "databricks":
        blind = [p for p in places if not known.units_per_hour.get(p)]
        if blind or not places:
            out.append("The limits on money do nothing for warehouses whose use per hour is not known yet. Import their history first.")
    return out


def money(v: float) -> str:
    return f"${v:.2f}" if v >= 0.01 or v == 0 else f"${v:.6f}"


def size(n: Optional[int]) -> str:
    v = float(n or 0)
    for unit in ("bytes", "KB", "MB", "GB", "TB", "PB"):
        if v < 1000 or unit == "PB":
            return f"{v:.0f} {unit}" if unit == "bytes" else f"{v:.1f} {unit}"
        v /= 1000
    return ""
