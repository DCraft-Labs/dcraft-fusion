"""Until when a request must be finished. The law it was made under decides.

The values are starting points that a lawyer has to confirm for the customer; each can be changed
in the settings. Checked on 25 December 2026.
"""
from __future__ import annotations

import calendar
from datetime import datetime, timedelta
from typing import Any, Dict, List, Optional

LAWS: Dict[str, Dict[str, Any]] = {
    "gdpr": {"name": "GDPR (European Union)", "months": 1,
             "note": "Article 12(3): one month after the request. It can be extended by two months if the person is told within the first."},
    "dpdp": {"name": "DPDP Act (India)", "days": 30,
             "note": "The law names no number of days for an erasure. The rules of 2025 allow at most 90 days for answering a grievance. 30 days is our suggestion."},
    "ccpa": {"name": "CCPA (California)", "days": 45,
             "note": "45 calendar days after the request. It can be extended once by 45 days if the person is told. The receipt must be confirmed within 10 business days."},
    "own": {"name": "Own value", "days": 30, "note": "Not from a law."},
}
DEFAULT = "own"


def _number(value: Any, most: int) -> Optional[int]:
    if isinstance(value, bool) or not isinstance(value, int):
        return None
    return value if 1 <= value <= most else None


def table(options: Dict[str, Any]) -> List[Dict[str, Any]]:
    """Every law with the time that counts for this customer."""
    own = options.get("deadlines") if isinstance(options.get("deadlines"), dict) else {}
    out = []
    for code, law in LAWS.items():
        given = own.get(code) if isinstance(own.get(code), dict) else {}
        months, days = _number(given.get("months"), 24), _number(given.get("days"), 730)
        if code == "own" and not (months or days):
            days = _number(options.get("erasure_deadline_days"), 730)  # the only setting of earlier versions
        changed = bool(months or days)
        if not changed:
            months, days = law.get("months"), law.get("days")
        out.append({"law": code, "name": law["name"], "months": months, "days": None if months else days, "note": law["note"],
                    "changed": changed})
    return out


def deadline(options: Dict[str, Any], law: str, start: datetime) -> datetime:
    found = next(x for x in table(options) if x["law"] == law)
    if not found["months"]:
        return start + timedelta(days=found["days"])
    month = start.month - 1 + found["months"]
    year, month = start.year + month // 12, month % 12 + 1
    return start.replace(year=year, month=month, day=min(start.day, calendar.monthrange(year, month)[1]))


def default_law(options: Dict[str, Any]) -> str:
    law = options.get("default_law")
    return law if law in LAWS else DEFAULT


def warn_days(options: Dict[str, Any]) -> int:
    return _number(options.get("warn_days"), 90) or 7
