"""Exports the imported cost in the FOCUS 1.5 format (Cost and Usage dataset, usage rows only).

We do not issue the invoice, and the amounts are our estimate from the prices the customer set.
FOCUS 1.5 then asks for 0 in BilledCost and EffectiveCost, so that joining this file with the
provider's own does not count anything twice. The estimate is in ContractedCost, ListCost and
``x_EstimatedCost``. ``metadata`` lists where the file departs from the standard.
"""
from __future__ import annotations

import csv
import io
import json
from datetime import date, datetime, time, timedelta, timezone
from decimal import Decimal
from typing import Any, Dict, Iterator, List, Optional
from uuid import UUID

from sqlalchemy import cast, func
from sqlalchemy.orm import Session
from sqlalchemy.types import Date

from app.models.cost_watch import CostPlace, CostPlaceHour
from app.models.platform import WarehouseQuery
from app.services.platform.cost_idle import UNIT_PRICE
from app.services.platform.cost_waste import options, owned, price_of, tb_of

VERSION = "1.5"
COLUMNS = (
    "BilledCost", "BillingAccountId", "BillingAccountName", "BillingCurrency", "BillingPeriodEnd", "BillingPeriodStart",
    "ChargeCategory", "ChargeClass", "ChargeDescription", "ChargeFrequency", "ChargePeriodEnd", "ChargePeriodStart",
    "ConsumedQuantity", "ConsumedUnit", "ContractedCost", "EffectiveCost", "HostProviderName", "InvoiceIssuerName",
    "ListCost", "PricingCategory", "PricingQuantity", "PricingUnit", "ResourceId", "ResourceName", "ResourceType",
    "ServiceCategory", "ServiceName", "ServiceProviderName", "ServiceSubcategory",
    "x_CostBasis", "x_EstimatedCost", "x_QueryCount", "x_RoleName", "x_UserName",
)
PROVIDERS = {  # who sells it, what it is called, FOCUS service category and subcategory
    "snowflake": ("Snowflake", "Snowflake Virtual Warehouses", "Databases", "Data Warehouses"),
    "databricks": ("Databricks", "Databricks SQL", "Databases", "Data Warehouses"),
    "bigquery": ("Google Cloud", "BigQuery", "Databases", "Data Warehouses"),
    "redshift": ("AWS", "Amazon Redshift", "Databases", "Data Warehouses"),
    "redshift_serverless": ("AWS", "Amazon Redshift Serverless", "Databases", "Data Warehouses"),
    "trino": ("Trino", "Trino", "Analytics", "Data Processing"),
}
UNITS = {"snowflake": "Credits", "databricks": "DBUs", "redshift": "Node-Hours", "redshift_serverless": "RPU-Hours"}
BASIS = "Estimate: usage times the price set in this product. Not an invoice."


def _stamp(d: date) -> str:
    return datetime.combine(d, time.min, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _plain(value: Optional[float]) -> Optional[str]:
    """No exponent: FOCUS allows one, but many readers of CSV do not."""
    if value is None:
        return None
    text = format(Decimal(repr(float(value))), "f")
    return text.rstrip("0").rstrip(".") if "." in text else text


def _safe(value: Optional[str]) -> Optional[str]:
    """User and role names come from outside. A spreadsheet must not run one as a formula."""
    return "'" + value if value and value[0] in "=+-@\t\r" else value


def month_of(text: str) -> date:
    return datetime.strptime(text, "%Y-%m").date()


def _after(first: date) -> date:
    return (first + timedelta(days=32)).replace(day=1)


def rows(db: Session, bank_id: Optional[UUID], first: date) -> Iterator[Dict[str, Any]]:
    q, h, after = WarehouseQuery, CostPlaceHour, _after(first)
    start, end = (datetime.combine(d, time.min, timezone.utc) for d in (first, after))
    account = str(bank_id) if bank_id else "default"

    def row(engine: str, day: date, what: str, usd: float, quantity: Optional[float], unit: Optional[str], place: Optional[str],
            name: Optional[str], subject: Optional[str], role: Optional[str], runs: Optional[int]) -> Dict[str, Any]:
        provider, service, category, sub = PROVIDERS[engine]
        cost = _plain(usd)
        return {
            "BilledCost": "0", "EffectiveCost": "0", "ContractedCost": cost, "ListCost": cost, "x_EstimatedCost": cost,
            "BillingAccountId": account, "BillingAccountName": None, "BillingCurrency": "USD",
            "BillingPeriodStart": _stamp(first), "BillingPeriodEnd": _stamp(after),
            "ChargePeriodStart": _stamp(day), "ChargePeriodEnd": _stamp(day + timedelta(days=1)),
            "ChargeCategory": "Usage", "ChargeClass": None, "ChargeDescription": what, "ChargeFrequency": "Usage-Based",
            "ConsumedQuantity": _plain(quantity), "ConsumedUnit": unit, "PricingQuantity": _plain(quantity), "PricingUnit": unit,
            "PricingCategory": "Other", "HostProviderName": None, "InvoiceIssuerName": provider,
            "ServiceProviderName": provider, "ServiceName": service, "ServiceCategory": category, "ServiceSubcategory": sub,
            "ResourceId": _safe(place), "ResourceName": _safe(name), "ResourceType": "Warehouse" if place else None,
            "x_CostBasis": BASIS, "x_QueryCount": runs, "x_UserName": _safe(subject), "x_RoleName": _safe(role)}

    day = cast(func.timezone("UTC", q.started_at), Date)
    by_slots = q.bytes_billed.is_(None)
    names = {p.place: p.name for p in owned(db.query(CostPlace), CostPlace, bank_id)}
    for r in (owned(db.query(q.engine, day.label("day"), q.subject, q.role_name, q.place, by_slots.label("slots"), func.count().label("runs"),
                             func.sum(q.cost_usd).label("usd"), func.sum(q.units).label("units"),
                             func.sum(q.bytes_scanned).label("read"), func.sum(q.bytes_billed).label("billed")), q, bank_id)
              .filter(q.started_at >= start, q.started_at < end, q.cost_usd.isnot(None))
              .group_by(q.engine, day, q.subject, q.role_name, q.place, by_slots).order_by(day, q.engine).yield_per(1000)):
        if r.engine not in PROVIDERS:
            continue
        if r.engine in UNITS:
            quantity, unit = r.units, UNITS[r.engine]
        elif r.engine == "bigquery" and r.slots:
            quantity, unit = r.units, "Slot-Hours"
        else:
            quantity = (r.billed if r.engine == "bigquery" else r.read or 0) / tb_of(r.engine)
            unit = "TiB" if r.engine == "bigquery" else "TB"
        yield row(r.engine, r.day, f"Queries on {PROVIDERS[r.engine][1]}", r.usd, quantity, unit, r.place, names.get(r.place, r.place),
                  r.subject, r.role_name, r.runs)
    # Not for Databricks: the cost of its queries is a share of the whole hour, idle time included.
    engines = options(db, bank_id).get("engines") or {}
    hour = cast(func.timezone("UTC", h.hour), Date)
    for r in (owned(db.query(h.engine, hour.label("day"), h.place, func.sum(h.idle_units).label("idle")), h, bank_id)
              .filter(h.hour >= start, h.hour < end, h.idle_units > 0, h.engine == "snowflake").group_by(h.engine, hour, h.place).order_by(hour, h.engine)):
        price = price_of((engines.get(r.engine) or {}).get(UNIT_PRICE[r.engine]))
        if price is not None:
            yield row(r.engine, r.day, "Warehouse running without a query", r.idle * price, r.idle,
                      "Credits", r.place, names.get(r.place, r.place), None, None, None)


def as_csv(db: Session, bank_id: Optional[UUID], first: date) -> Iterator[str]:
    buffer = io.StringIO()
    writer = csv.DictWriter(buffer, COLUMNS, lineterminator="\r\n")
    writer.writeheader()
    for i, r in enumerate(rows(db, bank_id, first), 1):
        writer.writerow(r)
        if i % 500 == 0:
            yield buffer.getvalue()
            buffer.seek(0)
            buffer.truncate()
    yield buffer.getvalue()


def metadata(db: Session, bank_id: Optional[UUID], first: date) -> Dict[str, Any]:
    q = WarehouseQuery
    start, end = (datetime.combine(d, time.min, timezone.utc) for d in (first, _after(first)))
    unpriced = (owned(db.query(func.count()).select_from(q), q, bank_id)
                .filter(q.started_at >= start, q.started_at < end, q.cost_usd.is_(None)).scalar())
    departures: List[str] = [
        "ListCost and ContractedCost are both our estimate with the price set in this product. The provider's list price is not known.",
        "EffectiveCost and BilledCost are 0, as FOCUS asks of a tool that does not issue the invoice. Use x_EstimatedCost.",
        "InvoiceIssuerName is the seller of the warehouse. If a reseller or a cloud marketplace bills you, change it.",
        "Only queries and idle warehouse time are in the file. Storage, network and other charges are not.",
    ]
    if unpriced:
        departures.append(f"{unpriced} queries of this month are missing, because their cost is not known (no price, or not reported yet).")
    return {"DataGenerator": "Fusion CDC Engine", "FocusVersion": VERSION, "Dataset": "CostAndUsage",
            "Delivery": "Overwrite: a file holds the whole month and replaces earlier ones of that month.",
            "BillingPeriod": first.strftime("%Y-%m"), "Columns": list(COLUMNS), "QueriesWithoutCost": unpriced, "Departures": departures}


def metadata_text(db: Session, bank_id: Optional[UUID], first: date) -> str:
    return json.dumps(metadata(db, bank_id, first), indent=2)
