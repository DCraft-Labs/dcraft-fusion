"""What a change of a table does to its copy: compares the same rows and columns before and after the change.

Nothing here reads or stores anything. A finding names columns and counts rows, it never holds a value.
"""
from __future__ import annotations

import re
from decimal import Decimal, InvalidOperation
from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Set, Tuple

from app.services.platform.capture_columns import Choice
from app.services.platform.lineage_steps import HIDES, PARTIAL, Origin, follow

ABSENT = 4  # hidden better than anything in HIDES: the column is not there
_NUMBERS = {"decimal": 5, "double": 4, "float": 3, "long": 2, "int": 1}
# The writers name types as their destination does
_SAME_TYPE = {"numeric": "decimal", "bigint": "long", "int8": "long", "int64": "long", "integer": "int", "int4": "int", "int32": "int", "smallint": "int", "double precision": "double",
              "float8": "double", "float64": "double", "real": "float", "float4": "float", "float32": "float", "timestamp with time zone": "timestamptz",
              "timestamp without time zone": "timestamp", "varchar": "string", "text": "string", "character varying": "string"}
_LESS = {("timestamp", "date"), ("timestamp", "time"), ("timestamptz", "date"), ("timestamptz", "time"), ("timestamptz", "timestamp")}
_DAY = re.compile(r"^\d{4}-\d\d-\d\d")


class Side(NamedTuple):
    """The settings of a table before or after the change."""
    steps: List[Dict[str, Any]]
    keys: List[str]  # empty: the table's own
    choice: Choice

    def as_dict(self) -> Dict[str, Any]:
        columns = self.choice.columns
        return {"steps": self.steps, "keys": self.keys, "columns": None if columns is None else sorted(columns), "renames": self.choice.renames}


class Finding(NamedTuple):
    kind: str
    text: str
    asks: bool = True  # a person has to say yes. False: only good to know
    column: Optional[str] = None
    rows: int = 0


def _n(count: int) -> str:
    return "1 row" if count == 1 else f"{count} rows"


def _names(names: Iterable[str]) -> str:
    return ", ".join(sorted(names))


# ---------------------------------------------------------------- rows
def judge(old: Optional[Dict[str, Any]], new: Dict[str, Any], fresh: bool) -> List[Finding]:
    """``old`` and ``new``: answers of ``step_preview.try_on`` for the same rows. ``old`` is None when the
    settings of today cannot run; the rows of the source stand in for it. ``fresh``: the table is not copied yet."""
    if old is None or old["refused"]:
        old = {**new, "columns": [{**c, "type_after": c["type_before"]} for c in new["columns"] if c["type_before"]], "findings": [],
               "rows": [{**r, "after": r["before"], "error": None, "misfits": []} for r in new["rows"]]}
    out = _whole_rows(old, new)
    if not fresh and any(r["after"] is not None for r in new["rows"]):  # without a row the writer knows no columns
        out += _columns(old, new)
    return out + _values(old, new)


def _count(answer: Dict[str, Any], kind: str) -> int:
    return next((f["count"] for f in answer["findings"] if f["kind"] == kind), 0)


def _whole_rows(old: Dict[str, Any], new: Dict[str, Any]) -> List[Finding]:
    out = []
    if lost := sum(a["after"] is not None and b["after"] is None for a, b in zip(old["rows"], new["rows"])):
        out.append(Finding("lost_rows", f"{_n(lost)} would not be written any more. They are set aside with the dead letters.", rows=lost))
    if (again := _count(new, "duplicate_keys")) > _count(old, "duplicate_keys"):
        out.append(Finding("duplicate_keys", f"{_n(again)} have the same key ({', '.join(new['keys'])}) as another one and would be replaced by it.", rows=again))
    if (moved := _count(new, "keys_changed")) > _count(old, "keys_changed"):
        out.append(Finding("duplicate_keys", f"{_n(moved)} get another key from the steps. Later changes and deletes would not find them, so they stay twice.", rows=moved))
    children, before = ({f["text"].rpartition(" into the table ")[2].rstrip("."): f["count"] for f in a["findings"] if f["kind"] == "child_table"} for a in (new, old))
    for name in sorted(children.keys() | before.keys()):
        now, was = children.get(name, 0), before.get(name, 0)
        if now and now != was:
            out.append(Finding("more_rows", f"{_n(len(new['rows']))} become {_n(now)} in the table {name}" + (f", today {_n(was)}." if was else "."), rows=now))
        elif was and not now:
            out.append(Finding("lost_rows", f"The table {name} would get no rows any more. Those that are there stay.", rows=was))
    return out


def _columns(old: Dict[str, Any], new: Dict[str, Any]) -> List[Finding]:
    before, after = ({c["name"]: c["type_after"] for c in a["columns"] if c["type_after"]} for a in (old, new))
    out = []
    if gone := before.keys() - after.keys():
        out.append(Finding("empty_values", f"No longer filled: {_names(gone)}. New rows are empty there, the values of older rows stay."))
    for name in sorted(before.keys() & after.keys()):
        if before[name] != after[name]:
            out.append(Finding("changed_type", f"The column {name} becomes {after[name]}, today it is {before[name]}.", column=name))
    if added := after.keys() - before.keys():
        out.append(Finding("new_column", f"New: {_names(added)}. Rows that were written before stay empty there until the table is loaded again.", asks=False))
    return out


def _values(old: Dict[str, Any], new: Dict[str, Any]) -> List[Finding]:
    types_old, types_new = ({c["name"]: c["type_after"] for c in a["columns"] if c["type_after"]} for a in (old, new))
    empty: Dict[str, int] = {}
    less: Dict[str, int] = {}
    unfit: Dict[str, int] = {}
    loses: Dict[str, str] = {}
    other = 0
    for a, b in zip(old["rows"], new["rows"]):
        was, now = a["after"], b["after"]
        if was is None or now is None:
            continue
        changed = False
        for name in was.keys() & now.keys():
            x, y = was[name], now[name]
            changed = changed or x != y
            if x not in (None, "") and y in (None, ""):
                empty[name] = empty.get(name, 0) + 1
            elif x != y and _less_exact(x, y):
                less[name] = less.get(name, 0) + 1
                loses[name] = "loses digits" if _number(x) is not None else "is cut short"
        for name in set(b["misfits"]) - set(a["misfits"]):
            if name not in was:
                unfit[name] = unfit.get(name, 0) + 1
            elif now.get(name) not in (None, ""):
                empty[name] = empty.get(name, 0) + 1
        other += changed
    out = [Finding("empty_values", f"The column {name} becomes empty in {_n(count)} that have a value today.", column=name, rows=count) for name, count in sorted(empty.items())]
    out += [Finding("empty_values", f"The new column {name} stays empty in {_n(count)}, because the value does not fit its type.", column=name, rows=count) for name, count in sorted(unfit.items())]
    for name in sorted(types_old.keys() & types_new.keys()):
        if name in less:
            out.append(Finding("precision", f"The column {name} {loses[name]} in {_n(less[name])}.", column=name, rows=less[name]))
        elif narrower(types_old[name], types_new[name]):
            out.append(Finding("precision", f"The column {name} can lose a part of its values: {types_new[name]} holds less than {types_old[name]}. The rows that were tried do not.", column=name))
    if other:
        out.append(Finding("other_values", f"{_n(other)} get other values than today.", asks=False, rows=other))
    return out


def _shape(kind: str) -> Tuple[str, int, int]:
    base, _, rest = kind.lower().partition("(")
    size = [int(n) for n in re.findall(r"\d+", rest)] + [0]
    base = _SAME_TYPE.get(base.strip(), base.strip())
    return (base, size[0], size[1]) if len(size) > 1 else (base, 2000, 1000)  # a decimal without a size takes everything


def narrower(old: Optional[str], new: Optional[str]) -> bool:
    """Whether a type cannot hold every value of the other. From and to text is only a changed type."""
    if not old or not new or old == new:
        return False
    (a, digits_a, scale_a), (b, digits_b, scale_b) = _shape(old), _shape(new)
    if a == b == "decimal":
        return scale_b < scale_a or digits_b - scale_b < digits_a - scale_a
    if a in _NUMBERS and b in _NUMBERS:
        if b == "decimal":
            return a in ("double", "float") or digits_b - scale_b < (19 if a == "long" else 10)
        return _NUMBERS[b] < _NUMBERS[a] or (a == "long" and b in ("double", "float")) or (a == "int" and b == "float")
    return (a, b) in _LESS


def _number(value: Any) -> Optional[Decimal]:
    if value is None or isinstance(value, bool):
        return None
    try:
        found = Decimal(str(value))
    except InvalidOperation:
        return None
    return found if found.is_finite() else None


def _less_exact(a: Any, b: Any) -> bool:
    """Whether ``b`` is ``a`` with something cut off or rounded away."""
    x, y = _number(a), _number(b)
    if x is not None and y is not None:
        gap = abs(x - y)
        return gap != 0 and (gap < Decimal(1).scaleb(y.as_tuple().exponent) or gap <= abs(x) * Decimal("1e-7"))
    if not isinstance(a, str) or not isinstance(b, str):
        return False
    if _DAY.match(a) and _DAY.match(b):
        rest = a[len(b.rstrip("Z")):] if a.startswith(b.rstrip("Z")) else ""
        return bool(rest.strip("T0:.Z "))
    return bool(b) and a.startswith(b) and a.rstrip() != b.rstrip()


# ---------------------------------------------------------------- keys
def keys(before: Optional[Side], after: Side, own: List[str]) -> List[Finding]:
    """``own``: the key the source has, which it keeps different in every row. A few rows cannot show that."""
    old, new = set(before.keys or own) if before else None, set(after.keys or own)
    out = []
    if old is not None and old != new:
        out.append(Finding("duplicate_keys", f"The key becomes {_names(new)}, today it is {_names(old) or 'not known'}. Rows that were written before are not found by it, "
                                             "so changes of them can be there twice until the table is loaded again."))
    if old != new and not (own and all(k in new or after.choice.name_of(k) in new for k in own)):
        out.append(Finding("duplicate_keys", f"The source does not promise that {_names(new)} is different in every row. Rows with the same key replace each other."))
    return out


# ---------------------------------------------------------------- tagged columns
class Seen(NamedTuple):
    name: str
    column: Origin
    hides: int
    of: Set[str]  # tagged columns it holds


def readable(before: Optional[Side], after: Side, columns: List[Tuple[str, Optional[str]]], tagged: Dict[str, Set[str]]) -> List[Finding]:
    """Tagged columns whose values can be read after the change and could not before, wherever the steps put them.
    ``columns``: as the source names them. ``tagged``: limited tags of the table by column at the destination, lower case."""
    if not tagged:
        return []
    sides = [s for s in (before, after) if s]
    secret = {n for n, _ in columns if any(s.choice.name_of(n).lower() in tagged for s in sides)}
    was = _seen(before, columns, tagged, secret) if before else {}
    out = []
    for name, now in _seen(after, columns, tagged, secret).items():
        old = was.get(name)
        if now.of and now.hides <= HIDES[PARTIAL] and now.hides < (old.hides if old and old.of else ABSENT):
            tags = _names({t for n in now.of for t in _tags(n, sides, tagged)} | tagged.get(name, set()))
            what = "Parts of the column" if now.hides == HIDES[PARTIAL] else "The column"
            held = "" if {n.lower() for n in now.of} == {name} else f" It holds {_names(now.of)}."
            out.append(Finding("readable", f"{what} {now.name} can be read after this change ({tags}).{held}", column=now.name))
        elif not now.column.sure and secret and not (old and not old.column.sure and _made(before, old) == _made(after, now)):
            out.append(Finding("readable", f"It is not known whether the column {now.name} shows values of {_names(secret)}: {now.column.why}.", column=now.name))
    return out


def _made(side: Optional[Side], seen: Seen) -> List[Dict[str, Any]]:
    return [side.steps[n - 1] for n in seen.column.steps if n <= len(side.steps)] if side else []


def _tags(name: str, sides: List[Side], tagged: Dict[str, Set[str]]) -> Set[str]:
    return {t for s in sides for t in tagged.get(s.choice.name_of(name).lower(), ())}


def _seen(side: Side, columns: List[Tuple[str, Optional[str]]], tagged: Dict[str, Set[str]], secret: Set[str]) -> Dict[str, Seen]:
    sent = [(side.choice.name_of(n), t) for n, t in columns if side.choice.copies(n)]
    source = {side.choice.name_of(n).lower(): n for n, _ in columns}
    made = follow(sent, side.steps)
    out = {}
    for prefix, found in [("", made.columns), *((f"{c.table}.", c.columns) for c in made.children)]:
        for c in found:
            name = prefix + c.name
            own = name.lower() in tagged
            holds = {source.get(n.lower(), n): HIDES[how] for n, how in c.inputs.items() if own or source.get(n.lower(), n) in secret}
            out[name.lower()] = Seen(name, c, min(holds.values(), default=ABSENT), set(holds))
    return out
