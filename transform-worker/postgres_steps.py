"""The transform steps of a connection to PostgreSQL. The writer and the preview both use this module.

The steps themselves are those of ``engine.py``. This module gives them rows with the types of the
columns, finds the rows they do not work on, and never puts a value into an error or a log.
"""
from __future__ import annotations

import json
import os
import re
import threading
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, List, Optional, Sequence, Tuple

import duckdb
import pyarrow as pa

import sandbox
import tokens
from postgres_table import Key, Row, as_text, key_in  # noqa: F401  (key_in is also used from here)

_OUT = [("bool", "boolean"), ("int", "bigint"), ("uint", "numeric(20,0)"), ("float", "double precision"), ("double", "double precision"),
        ("decimal", "numeric"), ("date", "date"), ("timestamp", "timestamp"), ("time", "time"), ("struct", "jsonb"), ("list", "jsonb")]
# How a value of a column arrives. Everything else is text: decimals, dates, times, binary, nested values.
_IN = {"boolean": (pa.bool_(), bool), "integer": (pa.int64(), int), "bigint": (pa.int64(), int),
       "real": (pa.float64(), (int, float)), "double precision": (pa.float64(), (int, float))}
# What a value can cause. Every other error of the engine means that a step is wrong for all rows.
_BAD_VALUE = (duckdb.DataError, duckdb.InvalidInputException, pa.ArrowInvalid, pa.ArrowTypeError, OverflowError)
# engine.py takes a type it does not know for text, and an operation it does not know for "trim". The lake writer knows these.
_TYPES = {"integer": "int", "bigint": "long", "text": "string", "varchar": "string"}
_TEXT_OPERATIONS = {"upper", "lower", "trim", "ltrim", "rtrim", "substring", "replace", "concat", "lpad", "rpad"}
_PLACE = "_cdc_row"  # finds a row again after the steps


class StepsWrong(RuntimeError):
    """The steps cannot run on this table at all. Nothing may be written: a step could be a mask."""


@dataclass
class Done:
    rows: Dict[Key, Row]
    types: Dict[str, str]
    refused: Dict[Key, str] = field(default_factory=dict)  # rows the steps do not work on, and why


class _Failed(Exception):
    def __init__(self, step: Optional[int], cause: Exception):
        self.step, self.cause = step, cause


def _known(number: int, step: dict) -> dict:
    """The step as engine.py understands it."""
    kind, operation = step.get("type"), step.get("op") or step.get("operation") or "trim"
    if kind == "string_op" and operation == "reverse":
        column = '"' + str(step.get("column") or "").replace('"', '""') + '"'
        return {"type": "expression", "column": step.get("column"), "expression": f"reverse({column})", "output_column": step.get("output_column") or step.get("column")}
    if kind == "string_op" and operation not in _TEXT_OPERATIONS:
        raise StepsWrong(f"transform step {number} (string_op): the text operation {operation} is not supported")
    changed = {key: _TYPES.get(step[key], step[key]) for key in ("to_type", "output_type") if isinstance(step.get(key), str)}
    if isinstance(step.get("json_schema"), dict):
        changed["json_schema"] = {name: _TYPES.get(t, t) if isinstance(t, str) else t for name, t in step["json_schema"].items()}
    return {**step, **changed}


class Steps:
    def __init__(self, handlers: Dict[str, Callable], threads: int = 0, memory: str = ""):
        self._handlers, self._lock = handlers, threading.Lock()
        self._threads = threads or int(os.getenv("DUCKDB_THREADS", "2"))
        self._memory = memory or os.getenv("DUCKDB_MEMORY_LIMIT", "3GB")
        self._conn = None
        self._using = threading.Lock()  # so that nobody interrupts an engine that is closed already

    def interrupt(self) -> None:
        with self._using:
            if self._conn is not None:
                self._conn.interrupt()

    def run(self, steps: List[dict], keys: Sequence[str], rows: Dict[Key, Row], wanted: Dict[str, str],
            token: Optional[Callable[[str], str]] = None) -> Done:
        """``token`` makes the values of the mask token, for the customer of these rows."""
        unknown = {s.get("type") for s in steps} - self._handlers.keys()
        if unknown:
            raise StepsWrong(f"unknown transform steps: {', '.join(map(str, unknown))}")
        steps = [_known(number, step) for number, step in enumerate(steps, 1)]
        done = Done({}, {})
        # One run at a time, so the memory limit holds for the worker. Each has an engine of its own.
        with self._lock, sandbox.engine(self._threads, self._memory) as conn:
            if tokens.needed(steps):
                tokens.register(conn, token)
            self._use(conn)
            try:
                self._part(steps, keys, list(rows.items()), wanted, done)
            finally:
                self._use(None)
        return done

    def _use(self, conn: Optional[duckdb.DuckDBPyConnection]) -> None:
        with self._using:
            self._conn = conn

    def _part(self, steps: List[dict], keys: Sequence[str], items: List[Tuple[Key, Row]], wanted: Dict[str, str], done: Done) -> None:
        """Runs the steps on all rows at once, and on halves of them while some row does not work."""
        typed, table = False, None
        try:
            table, typed = _table([row for _, row in items], wanted)
            result = self._execute(steps, table)
        except (_Failed, *_BAD_VALUE) as exc:
            failed = exc if isinstance(exc, _Failed) else _Failed(None, exc)
            by_value = isinstance(failed.cause, _BAD_VALUE)
            if not by_value and typed:
                raise StepsWrong(_words(steps, failed)) from None
            if len(items) == 1:
                done.refused[items[0][0]] = _words(steps, failed)
                return
            half = len(items) // 2
            self._part(steps, keys, items[:half], wanted, done)
            self._part(steps, keys, items[half:], wanted, done)
            return
        out = {row.pop(_PLACE): row for row in result.to_pylist()}
        if result.num_rows != len(items) or any(not _same_key(row, out.get(i), keys) for i, (_, row) in enumerate(items)):
            raise StepsWrong("the transform steps change the key columns or the number of the rows, so later changes would not find their rows")
        done.rows.update((key, out[i]) for i, (key, _) in enumerate(items))
        for name, kind in _types(result.schema, steps, wanted).items():
            if name != _PLACE and done.types.setdefault(name, kind) != kind:
                done.types[name] = "text"

    def _execute(self, steps: List[dict], table: pa.Table) -> pa.Table:
        self._conn.register("rows_view", table)
        try:
            self._conn.execute("CREATE OR REPLACE TABLE staging AS SELECT * FROM rows_view")
        finally:
            self._conn.unregister("rows_view")
        for number, step in enumerate(steps):
            try:
                self._handlers[step["type"]](self._conn, step)
            except duckdb.OutOfMemoryException:
                raise RuntimeError("the transform engine is out of memory") from None
            except duckdb.InterruptException:
                raise
            except (duckdb.Error, KeyError, TypeError, ValueError) as exc:
                raise _Failed(number, exc) from None
        return self._conn.execute("SELECT * FROM staging").fetch_arrow_table()


def _table(rows: List[Row], wanted: Dict[str, str]) -> Tuple[pa.Table, bool]:
    """The rows for DuckDB, and whether every column has its own type. A column without any value must have it too:
    without a type DuckDB takes it for a number, and refuses the steps for text."""
    names = list(dict.fromkeys([*wanted, *(name for row in rows for name in row)]))
    arrays, typed = [], True
    for name in names:
        values = [json.dumps(v) if isinstance(v := row.get(name), (dict, list)) else v for row in rows]
        kind, takes = _IN.get(wanted.get(name, "text"), (pa.string(), str))
        if any(v is not None and (not isinstance(v, takes) or isinstance(v, bool) and takes is not bool) for v in values):
            kind, typed = None, False
        arrays.append(pa.array(values, type=kind))
    return pa.table([*arrays, pa.array(range(len(rows)), type=pa.int64())], names=[*names, _PLACE]), typed


def _same_key(before: Row, after: Optional[Row], keys: Sequence[str]) -> bool:
    def value(row: Row, key: str) -> Any:
        return json.dumps(v) if isinstance(v := row.get(key), (dict, list)) else v
    return after is not None and all(value(before, k) == value(after, k) for k in keys)


def _types(schema: pa.Schema, steps: List[dict], wanted: Dict[str, str]) -> Dict[str, str]:
    said, types = json.dumps(steps), {}
    for column in schema:
        if column.name in wanted and not re.search(rf"\b{re.escape(column.name)}\b", said):
            types[column.name] = wanted[column.name]
        else:
            types[column.name] = next((pg for arrow, pg in _OUT if str(column.type).startswith(arrow)), "text")
    return types


def _words(steps: List[dict], failed: _Failed) -> str:
    """What went wrong, without values: DuckDB repeats them in its messages, so only messages about the step are used."""
    if failed.step is None:
        return "its values have different types in one column"
    step, cause = steps[failed.step], failed.cause
    column = f" on {step['column']}" if step.get("column") else ""
    name = f"transform step {failed.step + 1} ({step.get('type')}{column})"
    if isinstance(cause, KeyError):
        return f"{name}: it has no {str(cause.args[0]) if cause.args else 'setting'}"
    if isinstance(cause, (duckdb.BinderException, duckdb.CatalogException, duckdb.ParserException)):
        return f"{name}: " + str(cause).split("\n", 1)[0].split(": ", 1)[-1][:300]
    if isinstance(cause, _BAD_VALUE):
        return f"{name}: it does not work on a value of this row"
    if type(cause) in (ValueError, sandbox.ExpressionRefused):  # from engine.py, about the step
        return f"{name}: {str(cause)[:300]}"
    return f"{name}: its settings are not valid"
