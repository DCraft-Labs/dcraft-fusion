"""Which columns seem to point at another table, and which missing rows are really missing. No database in here."""
from __future__ import annotations

import hashlib
import re
from datetime import datetime, timedelta
from typing import Any, Dict, List, NamedTuple, Optional, Sequence, Tuple

WAIT_MINUTES = 60  # how long a row may wait for the row it points at, unless a person says otherwise
MOST_WAITING = 10_000  # missing values that are followed
_KEY_ENDS = re.compile(r"(?i)(?<=.)(_id|_uuid|_key|(?<=[a-z0-9])Id)$")


class Table(NamedTuple):
    name: str  # schema.table at the source
    keys: Sequence[str]


class Link(NamedTuple):
    child: str
    child_columns: List[str]
    parent: str
    parent_columns: List[str]


def _plain(name: str) -> str:
    return re.sub(r"[_\s]", "", name).lower()


def _names_of(table: str) -> List[str]:
    """``public.order_categories`` is also what ``category`` or ``ordercategory`` means."""
    name = _plain(table.rsplit(".", 1)[-1])
    ways = [name]
    if name.endswith("ies"):
        ways.append(name[:-3] + "y")
    if name.endswith("es"):
        ways.append(name[:-2])
    if name.endswith("s"):
        ways.append(name[:-1])
    return ways


def guess(child: Table, columns: Sequence[str], tables: Sequence[Table]) -> List[Link]:
    """Links that the names suggest: ``customer_id`` and a table ``customers`` with one key column. A person decides
    whether it is one; a column that two tables could be meant by is left alone."""
    out = []
    schema = child.name.rpartition(".")[0]
    for column in columns:
        if [column] == list(child.keys):
            continue
        base = _plain(_KEY_ENDS.sub("", column))
        found = []
        for other in tables:
            if other.name == child.name or len(other.keys) != 1:
                continue
            key = other.keys[0]
            named = _KEY_ENDS.search(column) and base in _names_of(other.name) and (_plain(key) in ("id", "uuid", _plain(column)))
            same = _plain(column) == _plain(key) and _plain(key) not in ("id", "uuid") and _plain(_KEY_ENDS.sub("", key)) in _names_of(other.name)
            if named or same:
                found.append(other)
        near = [t for t in found if t.name.rpartition(".")[0] == schema] or found
        if len(near) == 1:
            out.append(Link(child.name, [column], near[0].name, list(near[0].keys)))
    return out


def mark(values: Tuple[Any, ...]) -> str:
    """A missing value is followed by its fingerprint, so that the value itself is not kept."""
    return hashlib.sha256(repr(tuple(str(v) for v in values)).encode()).hexdigest()[:20]


class Settled(NamedTuple):
    waiting: Dict[str, str]  # fingerprint: since when it is missing
    rows: int  # rows that have pointed at nothing for too long
    values: List[Tuple[Any, ...]]  # the missing values of those rows
    on_the_way: int  # rows whose target may still arrive


def settle(before: Dict[str, str], missing: Dict[Tuple[Any, ...], int], wait: timedelta, now: datetime) -> Settled:
    """``missing``: rows per value that points at nothing now. A value counts once it has been missing as long as a row may wait."""
    waiting: Dict[str, str] = {}
    rows, late, values = 0, 0, []
    for value, count in missing.items():
        key = mark(value)
        since = before.get(key) or now.isoformat()
        waiting[key] = since
        if now - datetime.fromisoformat(since) >= wait:
            rows += count
            values.append(value)
        else:
            late += count
    return Settled(waiting, rows, values, late)


def wait_of(minutes: Optional[int]) -> timedelta:
    return timedelta(minutes=WAIT_MINUTES if minutes is None else minutes)
