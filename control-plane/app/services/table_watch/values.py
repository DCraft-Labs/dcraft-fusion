"""Finds values that look wrong in a sample of rows: a number that stands for "no value", a date nobody meant,
numbers kept as text, empty texts, one thing written in several ways. No database in here."""
from __future__ import annotations

import re
from collections import Counter
from datetime import date, datetime, timezone
from decimal import Decimal
from typing import Any, Dict, Iterable, List, Optional, Set

SENTINEL, DATE, NUMBER_TEXT, EMPTY, SPELLINGS = "sentinel", "placeholder_date", "number_text", "empty_text", "spellings"
KINDS = (SENTINEL, DATE, NUMBER_TEXT, EMPTY, SPELLINGS)

FEWEST_VALUES = 20  # fewer say nothing about a column
_NEGATIVE = (-1, -9, -99, -999, -9999, -99999)
_HIGH = (999, 9999, 99999, 999999)
_DAYS = (date(1970, 1, 1), date(1900, 1, 1), date(1, 1, 1), date(9999, 12, 31))
_NOTHING = ("", "null", "none", "nil", "n/a", "na", "-", "--", "?")
_NUMBER = re.compile(r"-?(0|[1-9]\d*)(\.\d+)?")
_PERSONAL_NAME = re.compile(r"name|mail|phone|mobile|msisdn|address|street|birth|dob|ssn|pan$|pan_|aadhaar|passport|licen[cs]e|card|account|iban|"
                            r"(^|_)ip($|_)|gender|salary|income|religion|health|diagnos", re.IGNORECASE)
_PERSONAL_VALUE = re.compile(r"[^@\s]+@[^@\s]+\.\w+|\+?\d[\d ()-]{6,}\d")


def _finding(column: str, kind: str, rows: int, of: int, examples: List[Any], rule: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    return {"column": column, "kind": kind, "rows": rows, "of": of, "examples": examples, "hidden": False, "rule": rule}


def _sentinel(column: str, numbers: List[Any]) -> Iterable[Dict[str, Any]]:
    counts = Counter(numbers)
    for value in (*_NEGATIVE, *_HIGH):
        n = counts.get(value, 0)
        if n < 3 or n * 100 < len(numbers):
            continue
        others = [x for x in counts if x != value]
        if value < 0:
            alone = bool(others) and min(others) >= 0
        else:  # far above everything else
            alone = bool(others) and max(others) * 2 < value
        if alone:
            yield _finding(column, SENTINEL, n, len(numbers), [value], {"forbidden": [str(value)]})


def _day(value: Any) -> Optional[date]:
    if isinstance(value, datetime):
        at = value.astimezone(timezone.utc) if value.tzinfo else value
        return at.date() if (at.hour, at.minute, at.second, at.microsecond) == (0, 0, 0, 0) or at.date() == date(9999, 12, 31) else None
    return value if isinstance(value, date) else None


def _dates(column: str, values: List[Any]) -> Iterable[Dict[str, Any]]:
    days = Counter(_day(v) for v in values)
    for day in _DAYS:
        if not (n := days.get(day, 0)):
            continue
        one = next(v for v in values if _day(v) == day)
        if not isinstance(one, datetime):
            written = [day.isoformat()]
        else:  # as the source sends it: with and without a time zone
            written = [f"{day.isoformat()}T00:00:00{'Z' if one.tzinfo else ''}"]
        yield _finding(column, DATE, n, len(values), [day.isoformat()], {"forbidden": written})


def _texts(column: str, texts: List[str]) -> Iterable[Dict[str, Any]]:
    nothing = [t for t in texts if t.strip().lower() in _NOTHING]
    if len(nothing) >= 3:
        written = sorted(set(nothing))[:20]
        yield _finding(column, EMPTY, len(nothing), len(texts), written, {"forbidden": written})
    said = [t.strip() for t in texts if t.strip().lower() not in _NOTHING]
    if len(said) < FEWEST_VALUES:
        return
    numbers = [t for t in said if _NUMBER.fullmatch(t)]
    # Leading zeros and long runs of digits are codes, account numbers or phones, which must stay text.
    codes = any(len(t) > 1 and t[0] == "0" and t[1:2] != "." for t in said) or any(len(t) > 15 for t in numbers)
    if len(numbers) * 100 >= len(said) * 95 and not codes:
        yield _finding(column, NUMBER_TEXT, len(numbers), len(texts), numbers[:3])
    else:
        yield from _spellings(column, texts)


def _plain(text: str) -> str:
    return re.sub(r"[\s._-]+", " ", text).strip().casefold()


def _spellings(column: str, texts: List[str]) -> Iterable[Dict[str, Any]]:
    """Only in columns with few different values: free text is written in many ways on purpose."""
    written = Counter(t for t in texts if t.strip().lower() not in _NOTHING and len(t) <= 100)
    groups: Dict[str, List[str]] = {}
    for one, _ in written.most_common():
        groups.setdefault(_plain(one), []).append(one)
    mixed = [g for g in groups.values() if len(g) > 1]
    if not mixed or len(groups) > 50 or len(groups) * 2 > sum(written.values()):
        return
    rows = sum(written[one] for g in mixed for one in g[1:])
    yield _finding(column, SPELLINGS, rows, len(texts), mixed[:3], {"allowed": sorted(g[0] for g in groups.values())})


def judge(rows: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    """What looks wrong, per column. Columns of the copy itself (``_cdc_``) are not looked at."""
    out: List[Dict[str, Any]] = []
    for column in dict.fromkeys(k for row in rows for k in row):
        if column.startswith("_cdc_"):
            continue
        values = [v for row in rows if (v := row.get(column)) is not None]
        if len(values) < FEWEST_VALUES:
            continue
        if all(isinstance(v, (int, float, Decimal)) and not isinstance(v, bool) for v in values):
            out.extend(_sentinel(column, values))
        elif all(isinstance(v, date) for v in values):
            out.extend(_dates(column, values))
        elif all(isinstance(v, str) for v in values):
            out.extend(_texts(column, values))
    return out


def hide(findings: List[Dict[str, Any]], personal: Set[str]) -> List[Dict[str, Any]]:
    """Takes the values out of findings on columns that may hold personal data. ``personal``: the tagged columns,
    in lower case. A name or a look that says personal is enough: when in doubt, nothing is shown."""
    for f in findings:
        if f["kind"] in (SENTINEL, DATE):
            continue  # the value is the placeholder itself
        flat = [str(x) for e in f["examples"] for x in (e if isinstance(e, list) else [e])]
        said = [*flat, *(f["rule"] or {}).get("allowed", [])]
        if f["column"].lower() in personal or _PERSONAL_NAME.search(f["column"]) or any(_PERSONAL_VALUE.search(t) for t in said):
            f["examples"], f["hidden"] = [], True
            if f["kind"] != EMPTY:  # the words for "nothing" are no one's data
                f["rule"] = None
    return findings
