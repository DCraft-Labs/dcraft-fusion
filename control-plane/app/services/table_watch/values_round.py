"""When the copy of a table is looked at for values that seem wrong, what is kept of it, and what a person said."""
from __future__ import annotations

import logging
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal, InvalidOperation
from typing import Any, Callable, Dict, List, Optional, Set
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import ColumnTag
from app.models.table_watch import TableCheck, TableLimit
from app.services.platform import access_tables
from app.services.table_watch import copies, sources, values

log = logging.getLogger(__name__)

EVERY = timedelta(hours=1)
MOST_ROWS = 5000
_NUMBERS = ("int", "long", "float", "double", "decimal")


def personal_columns(db: Session, bank_id: Optional[UUID], table_ref: str) -> Set[str]:
    rows = access_tables.mine(db.query(ColumnTag.column_name), ColumnTag, bank_id).filter(ColumnTag.table_ref == table_ref, ColumnTag.tag != "none")
    return {name.lower() for (name,) in rows}


def findings_in(db: Session, bank_id: Optional[UUID], table_ref: str, rows: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    return values.hide(values.judge(rows), personal_columns(db, bank_id, table_ref))


def look(db: Session, check: TableCheck, wanted: bool, copy: Callable[[], copies.Copy], now: datetime) -> None:
    if not wanted:
        check.value_findings, check.values_at, check.values_problem = [], None, None
        return
    if check.values_at and now - check.values_at < EVERY:
        return
    check.values_at = now
    try:
        rows = copy().rows(check.copy_table, MOST_ROWS)
        found = findings_in(db, check.bank_id, check.copy_table, rows)
    except Exception as exc:
        if said := sources.in_our_words(exc):
            check.values_problem = said
        else:
            log.warning("the values of %s could not be looked at: %s", check.source_table, type(exc).__name__)
            check.values_problem = f"The values could not be looked at ({type(exc).__name__}). We try again in an hour."
        return  # what was found before stays: not being able to look is no good news
    since = {(f["column"], f["kind"]): f.get("since") for f in check.value_findings or []}
    check.value_findings = [{**f, "since": since.get((f["column"], f["kind"])) or now.isoformat()} for f in found]
    check.values_problem = None


def said_normal(own: Optional[TableLimit]) -> Set[tuple]:
    return {(n["column"], n["kind"]) for n in (own.normal_values or [] if own else [])}


def shown(findings: Optional[List[Dict[str, Any]]], own: Optional[TableLimit]) -> List[Dict[str, Any]]:
    """Every finding, with whether a person said that it is normal."""
    quiet = said_normal(own)
    return [{**f, "normal": (f["column"], f["kind"]) in quiet} for f in findings or []]


def _as_typed(value: Any, kind: str) -> Any:
    """A sample of a source says times and numbers as texts."""
    try:
        if value is None:
            return None
        if kind in _NUMBERS:
            return Decimal(str(value))
        if kind == "date":
            return date.fromisoformat(value)
        if kind in ("timestamp", "timestamptz"):
            at = datetime.fromisoformat(value.replace("Z", "+00:00"))
            return at if at.tzinfo or kind == "timestamp" else at.replace(tzinfo=timezone.utc)
        return value if kind == "string" else None
    except (ValueError, TypeError, AttributeError, InvalidOperation):
        return None


def typed(columns: List[Dict[str, Any]], rows: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    kinds = {c["name"]: c["type"] for c in columns}
    return [{name: _as_typed(value, kinds.get(name, "")) for name, value in row.items()} for row in rows]
