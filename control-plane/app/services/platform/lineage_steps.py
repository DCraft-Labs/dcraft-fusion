"""Follows every column of a table through its transform steps.

The steps are those of ``cdc-sink-go/steps.go``, ``platform-go/internal/connect/steps`` and
``transform-worker/engine.py``; names and defaults of new columns are the same there.
"""
from __future__ import annotations

from dataclasses import dataclass, field, replace
from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Tuple

from app.services.platform.lineage_sql import CHANGED, HASHED, SAME, reads

PARTIAL = "partial"  # a mask that leaves a part readable
HIDES = {SAME: 0, CHANGED: 1, PARTIAL: 2, HASHED: 3}
_MASKS = {"last4": PARTIAL, "first4": PARTIAL, "email": PARTIAL, "hash": HASHED, "keyed_hash": HASHED, "token": HASHED}  # any other empties the column
_TYPES = {"str": "string", "text": "string", "varchar": "string", "integer": "int", "bigint": "long", "bool": "boolean"}


@dataclass
class Origin:
    """Where the value of one column comes from."""
    name: str
    type: Optional[str] = None  # None: only the writer knows it
    inputs: Dict[str, str] = field(default_factory=dict)  # column that was sent: same | changed | partial | hashed
    steps: List[int] = field(default_factory=list)  # numbers of the steps, from 1
    sure: bool = True
    why: str = ""  # when not sure


class Child(NamedTuple):
    table: str
    columns: List[Origin]


class Result(NamedTuple):
    columns: List[Origin]
    children: List[Child]


class _Table:
    def __init__(self, columns: Iterable[Tuple[str, Optional[str]]]):
        self.by_name = {name.lower(): Origin(name, kind, {name: SAME}) for name, kind in columns}
        self.known = bool(self.by_name)

    def get(self, name: str) -> Origin:
        found = self.by_name.get(name.lower())
        if found is not None:
            return found
        if not self.known:  # the source has not sent its columns yet, so the name in the step is all there is
            return Origin(name, None, {name: SAME})
        return Origin(name, None, {}, [], False, f"the table has no column {name}")

    def put(self, number: int, out: str, kind: Optional[str], from_: Dict[str, str], sure: bool = True, why: str = "") -> None:
        """``from_``: columns of the table as it is before the step, and what the step does to each."""
        made = Origin(out, kind, {}, [], sure, why)
        for name, how in from_.items():
            origin = self.get(name)
            made.steps += origin.steps
            if not origin.sure:
                made.sure, made.why = False, made.why or origin.why
            for column, before in origin.inputs.items():
                now = max(before, how, key=HIDES.__getitem__)
                made.inputs[column] = min(made.inputs.get(column, now), now, key=HIDES.__getitem__)
        made.steps = sorted({*made.steps, number})
        before = self.by_name.get(out.lower())
        self.by_name[out.lower()] = replace(made, name=before.name if before else out)


def follow(columns: Iterable[Tuple[str, Optional[str]]], steps: List[Dict[str, Any]]) -> Result:
    table, children = _Table(columns), []
    for number, step in enumerate(steps or [], 1):
        if not isinstance(step, dict):
            continue
        child = _step(table, number, step)
        if child:
            children.append(child)
    return Result(list(table.by_name.values()), children)


def _text(step: Dict[str, Any], *keys: str, default: str = "") -> str:
    return next((str(step[k]) for k in keys if step.get(k) not in (None, "")), default)


def _type(name: Any) -> str:
    name = str(name or "string").lower()
    return _TYPES.get(name, name)


def _step(table: _Table, number: int, step: Dict[str, Any]) -> Optional[Child]:
    kind, column = _text(step, "type"), _text(step, "column")
    out = _text(step, "output_column", default=column)
    if kind == "cast":
        table.put(number, out, _type(step.get("to_type")), {column: CHANGED})
    elif kind == "string_op":
        table.put(number, out, "string", {column: CHANGED})
    elif kind in ("math_op", "math"):
        _expression(table, number, _text(step, "expression", default='"' + column.replace('"', '""') + '"'), out, _type(step.get("output_type") or "double"))
    elif kind == "date_op":
        operation, read = _text(step, "operation", default="year"), {column: CHANGED}
        other = (step.get("extra") or {}).get("other") if isinstance(step.get("extra"), dict) else None
        if operation == "date_diff" and other:
            read[str(other)] = CHANGED
        table.put(number, _text(step, "output_column", default=f"{column}_{operation}"), "string", read)
    elif kind == "json_extract":
        table.put(number, _text(step, "output_column", default=f"{column}_extracted"), _type(step.get("output_type")), {column: CHANGED})
    elif kind in ("json_flatten_inline", "flatten_inline"):
        fields, names = step.get("json_schema") or {}, step.get("output_columns") or {}
        for name, to in (fields.items() if isinstance(fields, dict) else ()):
            table.put(number, str((names.get(name) if isinstance(names, dict) else None) or f"{column}_{name}"), _type(to), {column: CHANGED})
    elif kind in ("json_flatten_child", "flatten_child_table"):
        return _child(table, number, step, column)
    elif kind == "mask":
        how = _MASKS.get(_text(step, "strategy", default="last4"))
        table.put(number, out, "string", {column: how} if how else {})
    elif kind == "expression":
        _expression(table, number, _text(step, "expression"), _text(step, "output_column", default="expr_result"), step.get("output_type") and _type(step["output_type"]))
    elif out or kind == "udf":
        table.put(number, out or "udf_result", None, {column: CHANGED} if column else {}, False,
                  "a function of your own makes it" if kind == "udf" else f"the step {kind or 'without a type'} is not known here")
    return None


def _expression(table: _Table, number: int, text: str, out: str, kind: Optional[str]) -> None:
    found = reads(text, [o.name for o in table.by_name.values()])
    if kind is None and out.lower() in table.by_name:
        kind = table.by_name[out.lower()].type  # it is written back into the column
    table.put(number, out, kind, found.columns, found.sure, found.why)


def _child(table: _Table, number: int, step: Dict[str, Any], column: str) -> Child:
    key = _text(step, "parent_pk", default="id")
    scratch = _Table([])
    scratch.by_name, scratch.known = dict(table.by_name), table.known
    scratch.put(number, f"parent_{key}", table.get(key).type, {key: SAME})
    scratch.put(number, "item", "string", {column: CHANGED})
    return Child(_text(step, "child_table", default=f"{column}_items"), [scratch.by_name[f"parent_{key}".lower()], scratch.by_name["item"]])
