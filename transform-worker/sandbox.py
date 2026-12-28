"""The DuckDB that runs the steps of a customer: locked, empty, and used for one run.

What a customer writes is one expression on one row. It is checked on the tree of DuckDB's own parser
against the list in ``expression_functions.json``, which the control plane and the lake writer share.
"""
from __future__ import annotations

import json
from contextlib import contextmanager, suppress
from pathlib import Path
from typing import Any, Iterator, Set

import duckdb

import keyed_hash

_LIST = json.loads((Path(__file__).parent / "expression_functions.json").read_text())
_FUNCTIONS = frozenset(_LIST["functions"]) | frozenset(_LIST["operators"])
_WINDOWS = frozenset(_LIST["windows"]) | {"count_star"}
_PARTS = frozenset({"BETWEEN", "CASE", "CAST", "COLLATE", "COLUMN_REF", "COMPARISON", "CONJUNCTION", "CONSTANT", "FUNCTION", "LAMBDA",
                    "OPERATOR", "WINDOW"})
_MOST_REMEMBERED = 1000
_good: Set[str] = set()  # expressions that passed; the check costs less than a millisecond, but runs for every batch


class ExpressionRefused(ValueError):
    """The words are about the step, never about a value of a row."""


@contextmanager
def engine(threads: int, memory: str) -> Iterator[duckdb.DuckDBPyConnection]:
    """A new DuckDB that is gone afterwards, so no run finds a table, view or function of another one."""
    conn = duckdb.connect(":memory:", config={"threads": threads, "memory_limit": memory})
    try:
        keyed_hash.register(conn)  # for the mask step; an expression may not call it
        conn.execute("SET TimeZone = 'UTC'")
        with suppress(duckdb.CatalogException):  # DuckDB 0.10.3 does not have it and always works like this
            conn.execute("SET ieee_floating_point_ops = false")  # a division by zero is empty, not infinite
        conn.execute("SET temp_directory = ''")
        # DuckDB before 1.1 opens files for sniff_csv also without external access (CVE-2024-41672), so its file system goes too.
        conn.execute("SET disabled_filesystems = 'LocalFileSystem'")
        conn.execute("SET enable_external_access = false")
        conn.execute("SET lock_configuration = true")
        yield conn
    finally:
        conn.close()


def checked(conn: duckdb.DuckDBPyConnection, expression: Any) -> str:
    """The expression in brackets, when it is one that a step may have. Otherwise raises ``ExpressionRefused``."""
    if not isinstance(expression, str):
        raise ExpressionRefused("the expression is not a text")
    if expression not in _good:
        _check(conn, expression)
        if len(_good) >= _MOST_REMEMBERED:
            _good.clear()
        _good.add(expression)
    return _bracketed(expression)


def _bracketed(expression: str) -> str:
    """The same text is checked and run. The new line ends a comment, which would hide the closing bracket."""
    return f"({expression}\n)"


def _check(conn: duckdb.DuckDBPyConnection, expression: str) -> None:
    tree, plain = (_tree(conn, f"SELECT {_bracketed(text)}") for text in (expression, "1"))
    if tree.get("error"):
        if tree.get("error_type") == "parser":
            raise ExpressionRefused(f"the expression cannot be read: {str(tree.get('error_message'))[:200]}")
        raise ExpressionRefused("a step is one expression, not a statement")
    statements = tree["statements"]
    if len(statements) != 1:
        raise ExpressionRefused("the expression holds several statements")
    node, wanted = statements[0]["node"], plain["statements"][0]["node"]
    if len(node.get("select_list") or ()) != 1 or any(node.get(k) != v for k, v in wanted.items() if k != "select_list"):
        raise ExpressionRefused("a step is one expression on the columns of one row, without a query around it")
    waiting = [node["select_list"][0]]
    while waiting:
        part = waiting.pop()
        if isinstance(part, list):
            waiting.extend(part)
        elif isinstance(part, dict):
            _judge(part)
            if part.get("class") != "CONSTANT":
                waiting.extend(part.values())


def _judge(part: dict) -> None:
    kind = part.get("class")
    if kind is None:
        if "from_table" in part or "statements" in part:
            raise ExpressionRefused("the expression holds a query")
        return
    if kind == "SUBQUERY":
        raise ExpressionRefused("the expression holds a query. A step works on the columns of one row")
    if kind not in _PARTS:
        raise ExpressionRefused(f"the expression uses {str(kind).lower()}, which is not allowed in a step")
    name = str(part.get("function_name") or "").lower()
    if kind == "FUNCTION" and name not in _FUNCTIONS or kind == "WINDOW" and name not in _WINDOWS:
        if name in _WINDOWS:
            raise ExpressionRefused(f"the function {name} works on several rows. A step works on one row")
        raise ExpressionRefused(f"the function {name[:60]} is not allowed in a step")


def _tree(conn: duckdb.DuckDBPyConnection, sql: str) -> dict:
    try:
        # DuckDB itself counts brackets and quotes here, exactly as it does when the step runs.
        found = conn.execute("SELECT CAST(json_serialize_sql(CAST(? AS VARCHAR)) AS VARCHAR)", [sql]).fetchone()[0]
        return json.loads(found)
    except (duckdb.Error, RecursionError, ValueError):
        raise ExpressionRefused("the expression cannot be read") from None
