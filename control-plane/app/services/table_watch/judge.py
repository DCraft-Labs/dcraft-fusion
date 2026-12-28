"""Decides from measurements. No database and no clock in here, so that every case can be tested."""
from __future__ import annotations

import re
from datetime import datetime, timedelta
from typing import Any, Dict, List, NamedTuple, Optional, Tuple

BEHIND_MINUTES, DROP_PERCENT, EMPTY_POINTS = 30, 30, 20  # what applies while nobody set a limit
FEWEST_ROWS = 100  # below this a share of the rows says nothing
ROUNDING = timedelta(seconds=1)  # a copy may keep times less exactly
DAY = timedelta(days=1)
KEPT_SHARES = 8
NEW_NORMAL = timedelta(days=3)  # after this long, more empty values are how the table is

_AFTER = r"(_?(at|on|time|date|datetime|ts|timestamp|dt|when|utc))?$"
_CHANGED = re.compile(r"^(row_?|record_?|last_?|gmt_?|date_?|time_?|sys_?|db_?)*(updated?|modified|modify|changed?|modification|upd|mod)" + _AFTER)
_CREATED = re.compile(r"^(row_?|record_?|gmt_?|date_?|time_?|sys_?|db_?)*(created?|creation|inserted?|added|ingested|event)" + _AFTER)


class TimeColumn(NamedTuple):
    name: str
    indexed: bool  # an index starts with it


def choose(columns: List[TimeColumn], small: bool) -> Tuple[Optional[str], Optional[str]]:
    """``(column, why not)``: the column that tells when a row was written. Only names that say so are taken, because
    a due date or a birthday tells nothing, and only where asking does not read a large table."""
    ranked = sorted((c for c in columns if _rank(c.name)), key=lambda c: (_rank(c.name), c.name))
    if not ranked:
        return None, "No column says when a row was written. Choose one."
    usable = [c for c in ranked if c.indexed] or (ranked if small else [])
    if not usable:
        return None, (f"The column {ranked[0].name} has no index, and asking for its newest value would read the whole table. "
                      "Add an index at the source, or choose another column.")
    return usable[0].name, None


def _rank(name: str) -> int:
    plain = re.sub(r"(?<=[a-z0-9])(?=[A-Z])", "_", name).lower()
    return 1 if _CHANGED.match(plain) else 2 if _CREATED.match(plain) else 0


class Freshness(NamedTuple):
    awaited: Optional[datetime]
    behind_since: Optional[datetime]
    problem: Optional[str] = None


def needs_copy(source_newest: Optional[datetime], copy_newest: Optional[datetime], awaited: Optional[datetime]) -> bool:
    """Whether the copy has to be read again to know."""
    if awaited is not None:
        return True
    return source_newest is not None and (copy_newest is None or source_newest > copy_newest + ROUNDING)


def freshness(source_newest: Optional[datetime], copy_newest: Optional[datetime], awaited: Optional[datetime],
              behind_since: Optional[datetime], now: datetime) -> Freshness:
    """The copy is behind from the moment we saw a row at the source until the copy has that row. The time inside the
    row is not used for this: a quiet table with one new row is seconds behind, not days."""
    if source_newest is None:
        return Freshness(None, None)  # an empty table
    if source_newest > now + DAY:
        return Freshness(None, None, f"The newest value at the source lies in the future ({source_newest:%Y-%m-%d}), so this column "
                                     "cannot tell how fresh the copy is. Choose another one.")

    def has(row: datetime) -> bool:
        return copy_newest is not None and copy_newest + ROUNDING >= row

    if awaited is not None and awaited <= source_newest and not has(awaited):
        return Freshness(awaited, behind_since or now)
    # Either nothing was awaited, or it has arrived, or it was removed at the source.
    return Freshness(None, None) if has(source_newest) else Freshness(source_newest, now)


def is_behind(behind_since: Optional[datetime], limit_minutes: int, now: datetime) -> bool:
    return behind_since is not None and now - behind_since >= timedelta(minutes=limit_minutes)


def count_rows(before: List[List[Any]], rows: int, now: datetime) -> Tuple[List[List[Any]], int]:
    """The counts of the last day with the new one, and the most there were."""
    kept = [[at, n] for at, n in before if now - datetime.fromisoformat(at) <= DAY]
    most = max([n for _, n in kept] + [rows])
    return kept[-47:] + [[now.isoformat(), rows]], most


def lost_rows(before: Optional[int], rows: Optional[int], limit_percent: int) -> bool:
    if before is None or rows is None or before < FEWEST_ROWS:
        return False
    return (before - rows) * 100 >= before * limit_percent


class Sample(NamedTuple):
    """How empty the columns are in some rows of the copy."""
    rows: int
    empty: Dict[str, float]  # percent
    mark: Optional[str] = None  # how far the copy was read


def usual(kept: List[Dict[str, Any]]) -> Dict[str, float]:
    total: Dict[str, List[float]] = {}
    for one in kept:
        for column, share in one["empty"].items():
            got = total.setdefault(column, [0.0, 0.0])
            got[0] += share * one["rows"]
            got[1] += one["rows"]
    return {column: got[0] / got[1] for column, got in total.items() if got[1]}


def emptier(state: Dict[str, Any], found: Dict[str, Any], sample: Sample, limit_points: int, now: datetime,
            every: timedelta = timedelta(0)) -> Tuple[Dict[str, Any], Dict[str, Any]]:
    """``(state, columns with many more empty values than usual)``. ``state`` is ``{"kept": [...], "mark": ...}``.
    While something is wrong, the new shares do not become what is usual, or the alert would end by itself."""
    kept: List[Dict[str, Any]] = list(state.get("kept") or [])
    if sample.rows < FEWEST_ROWS:  # too few to judge: wait until there are more
        return state, found
    before = usual(kept)
    worse = {}
    for column, share in sample.empty.items():
        if column in before and share - before[column] >= limit_points:
            since = (found.get(column) or {}).get("since") or now.isoformat()
            if now - datetime.fromisoformat(since) < NEW_NORMAL:
                worse[column] = {"before": round(before[column], 1), "now": round(share, 1), "since": since}
    if not worse:
        accepted = [c for c, one in found.items() if c in sample.empty and now - datetime.fromisoformat(one["since"]) >= NEW_NORMAL]
        if accepted:
            kept = []
        if not kept or now - datetime.fromisoformat(kept[-1]["at"]) >= every:
            kept = kept[-(KEPT_SHARES - 1):] + [{"at": now.isoformat(), "rows": sample.rows,
                                                 "empty": {c: round(v, 2) for c, v in sample.empty.items()}}]
    return {"kept": kept, "mark": sample.mark}, worse
