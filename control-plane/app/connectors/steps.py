"""Which transform steps the ``connect`` service can run.

The Go code in ``platform-go/internal/connect/steps`` decides; a Go test compares the lists here
with it. The types of the columns are only known there, so the service can still refuse a step that
passes here, for example a text step on a number. It then stops writing and says why; it never
leaves out a step, because that could be a mask.
"""
from __future__ import annotations

from typing import Any, Dict, Iterable, List, Optional

from app.connectors import expressions

STEP_TYPES = frozenset({"cast", "string_op", "math_op", "date_op", "mask", "json_extract", "json_flatten_inline", "expression"})
CAST_TYPES = frozenset({"string", "str", "int", "integer", "long", "float", "double", "boolean", "bool", "date", "timestamp"})
TEXT_OPERATIONS = frozenset({"upper", "lower", "trim", "ltrim", "rtrim", "substring", "replace", "lpad", "rpad", "concat"})
DATE_OPERATIONS = frozenset({"year", "month", "day", "hour", "minute", "epoch", "date_format", "date_add", "date_diff"})
FUNCTIONS = frozenset({
    "upper", "ucase", "lower", "lcase", "trim", "ltrim", "rtrim", "sha256", "length", "len", "strlen",
    "coalesce", "ifnull", "nullif", "concat", "replace", "left", "right", "substring", "substr",
    "year", "month", "day", "hour", "minute", "abs", "round", "floor", "ceil", "ceiling",
})
# Masks: hash, keyed_hash, token, last4, first4 and email. Every other strategy, such as null, empties the column.

_ADDS_A_COLUMN = {"date_op": "{column}_{operation}", "json_extract": "{column}_extracted", "expression": "expr_result"}


def refused(steps: Any, key_columns: Iterable[str] = ()) -> Optional[str]:
    """Why the service would refuse these steps, or ``None``. ``steps`` is the list of steps of one stream."""
    if not steps:
        return None
    if not isinstance(steps, list):
        return "The transform steps are not a list."
    keys = {k.lower() for k in key_columns or ()}
    for number, step in enumerate(steps, 1):
        reason = _refused(step, keys) if isinstance(step, dict) else "it cannot be read"
        if reason:
            kind = step.get("type") if isinstance(step, dict) else None
            return f"Transform step {number} ({kind or 'no type'}): {reason}."
    return None


def refused_by_postgres(steps: Any) -> Optional[str]:
    """The PostgreSQL writer runs the steps of ``transform-worker/engine.py``, but writes one table and has no functions of its own."""
    for number, step in enumerate(steps if isinstance(steps, list) else (), 1):
        kind = step.get("type") if isinstance(step, dict) else None
        if kind == "json_flatten_child":
            return f"Transform step {number} ({kind}): PostgreSQL destinations do not get child tables. Use json_flatten_inline, or keep the column as JSON."
        if kind not in STEP_TYPES:
            return f"Transform step {number} ({kind or 'no type'}): this kind of step is not supported for this destination."
    return refused_expressions(steps)


def refused_expressions(steps: Any) -> Optional[str]:
    """For every destination: what a person writes as SQL is one expression on one row, see ``expressions.py``."""
    for number, step in enumerate(steps if isinstance(steps, list) else (), 1):
        if isinstance(step, dict) and (reason := _unsafe(step)):
            return f"Transform step {number} ({step.get('type')}): {reason}."
    return None


def _unsafe(step: Dict[str, Any], allowed: Optional[frozenset] = None) -> Optional[str]:
    """``allowed``: the functions of a service that has fewer than the common list."""
    kind, texts = step.get("type"), []
    if kind == "expression" or kind in ("math_op", "math") and step.get("expression") is not None:
        texts.append(step.get("expression"))
    if kind == "date_op" and isinstance(step.get("extra"), dict) and "other" in step["extra"]:
        texts.append(step["extra"]["other"])
    for text in texts:
        if not isinstance(text, str) or not text.strip():
            return "it has no expression"
        try:
            found = expressions.read(text)
        except expressions.Refused as exc:
            return f"the expression is refused: {exc}"
        for name in (*found.functions, *found.windows) if allowed is not None else ():
            if name.lower() not in allowed:
                return f"the function {name} is not supported"
    return None


def _refused(step: Dict[str, Any], keys: set) -> Optional[str]:
    kind = step.get("type")
    if kind not in STEP_TYPES:
        return "this kind of step is not supported for this destination"
    column = str(step.get("column") or "")
    types: List[Any] = []
    if kind == "cast":
        types = [step.get("to_type") or "string"]
    elif kind == "string_op":
        operation = step.get("op") or step.get("operation") or "trim"
        if operation not in TEXT_OPERATIONS:
            return f"the text operation {operation} is not supported"
    elif kind == "date_op":
        operation = step.get("operation") or "year"
        if operation not in DATE_OPERATIONS:
            return f"the date operation {operation} is not supported"
    elif kind == "json_flatten_inline":
        schema = step.get("json_schema") or {}
        if not isinstance(schema, dict):
            return "json_schema must be an object of names and types"
        types = list(schema.values())
    elif kind in ("math_op", "expression", "json_extract"):
        types = [step.get("output_type") or ("double" if kind == "math_op" else "string")]
    for name in types:
        if name not in CAST_TYPES:
            return f"the type {name} is not one of {', '.join(sorted(CAST_TYPES - {'str', 'bool', 'integer'}))}"
    if reason := _unsafe(step, FUNCTIONS):
        return reason
    if kind != "json_flatten_inline":
        out = step.get("output_column") or _ADDS_A_COLUMN.get(kind, "{column}").format(
            column=column, operation=step.get("operation") or "year")
        if str(out).lower() in keys:
            return f"it changes the key column {out}, so later deletes would not find the row. Write to another column"
    return None
