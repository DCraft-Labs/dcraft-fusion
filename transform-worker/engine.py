"""
DuckDB Transform Engine — the transform steps. Each run has a DuckDB of its own, see ``sandbox.py``.
"""
from __future__ import annotations

import logging
import os
import re
import threading
from typing import Any

import pyarrow as pa

import keyed_hash
import tokens
import sandbox

log = logging.getLogger(__name__)

# v1.2.40 Finding C (§6f): SQL-injection hardening for the step handlers.
# Column / output identifiers come from admin-authored pipeline config and
# are interpolated into DuckDB SQL via f-strings (column names and function
# names cannot be parameterized with ``?`` placeholders). We validate them
# against a strict identifier regex so a malicious config value like
# ``"id; DROP TABLE staging; --"`` cannot break out of the identifier
# position. String-literal parameters (replace ``from``/``to``, concat
# ``suffix``, lpad/rpad ``pad``) are escaped by doubling single quotes
# (the SQL standard) before being wrapped in ``'...'``.
_IDENT_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")


def _column(name: str, field: str = "column") -> str:
    """The name as SQL, in quotes: DuckDB reserves more words with every version, like ``at`` in 1.4. Steps that
    always wanted a plain name go on doing so."""
    if not isinstance(name, str) or not _IDENT_RE.match(name):
        raise ValueError(
            f"invalid SQL identifier for {field}: {name!r} "
            f"(must match {_IDENT_RE.pattern})"
        )
    return f'"{name}"'


def _sql_str_literal(s: Any) -> str:
    """Escape a Python value into a SQL string literal ``'...'`` by
    doubling single quotes (SQL standard). Used for string-literal
    parameters that cannot be bound via ``?`` because they're embedded in a
    larger dynamic SQL string (e.g. inside ``replace(col, '...', '...')``)."""
    return "'" + str(s).replace("'", "''") + "'"


def _quoted(name: Any) -> str:
    """A column name as SQL. One that somebody wrote in quotes stays as it is."""
    name = str(name)
    if re.fullmatch(r'"(?:[^"]|"")+"', name):
        return name
    return '"' + name.replace('"', '""') + '"'


# DuckDB type map
_DUCK_TYPES = {
    "string":    "VARCHAR",
    "str":       "VARCHAR",
    "int":       "INTEGER",
    "long":      "BIGINT",
    "double":    "DOUBLE",
    "float":     "FLOAT",
    "boolean":   "BOOLEAN",
    "bool":      "BOOLEAN",
    "timestamp": "TIMESTAMP",
    "date":      "DATE",
}


class DuckDBTransformEngine:
    """Runs the steps of messages in event format 1. One instance per worker process, nothing is kept between runs."""

    def __init__(self):
        self.threads = int(os.getenv("DUCKDB_THREADS", "2"))
        self.memory_limit = os.getenv("DUCKDB_MEMORY_LIMIT", "3GB")
        self._one = threading.Lock()  # one run at a time, so the memory limit holds for the worker
        # Defined here (not as class-level attr) so all handler functions are in scope
        self.STEP_HANDLERS = {
            "cast":                _apply_cast,
            "string_op":           _apply_string_op,
            "math_op":             _apply_math_op,
            "date_op":             _apply_date_op,
            "json_extract":        _apply_json_extract,
            "json_flatten_inline": _apply_json_flatten_inline,
            "json_flatten_child":  _apply_json_flatten_child,
            "mask":                _apply_mask,
            "expression":          _apply_expression,
            "udf":                 _apply_udf,
        }

    def execute_pipeline(self, rows: list[dict], steps: list[dict],
                         schema: pa.Schema | None = None
                         ) -> tuple[list[dict], dict, pa.Schema | None]:
        """
        Apply a sequence of transform steps to a list of row dicts.
        Returns ``(transformed_rows, child_tables, transformed_schema)``.

        v1.2.22 Bug B fix: the previous code bound the Python list of dicts
        via ``conn.execute("CREATE TABLE staging AS SELECT * FROM $1", [rows])``.
        DuckDB's $1 / $2 parameter binding does NOT accept a Python
        ``list[dict]`` — it raises ``duckdb.InvalidInputException: Unsupported
        parameter type for binding $1``. We now convert ``rows`` to a
        PyArrow Table with the explicit source schema (Fix A) and register
        it as a view, then ``CREATE TABLE staging AS SELECT * FROM rows_view``.

        v1.2.22 Bug A fix (continued): the transformed schema is captured
        from DuckDB's ``staging`` table via ``fetch_arrow_table().schema``
        so even all-NULL columns keep their declared type — callers pass
        this schema to ``IcebergWriter.write_batch`` so PyIceberg never
        sees a ``pa.null()`` column.
        """
        if not rows:
            return [], {}, schema

        # CDC rows arrive from the Redis JSON envelope, where the Rust/Python
        # CDC workers serialize MySQL DECIMAL/NUMERIC values as plain JSON
        # strings (there's no native decimal type in JSON) -- e.g.
        # {"amount": "100.0000"}. pa.Table.from_pylist(rows, schema=schema)
        # with an explicit decimal128 schema field does NOT accept a Python
        # str for that field ("ArrowTypeError: int or Decimal object
        # expected, got str") -- only int/float/decimal.Decimal. Initial
        # load never hits this because it reads native Decimal objects
        # straight from the DB cursor. Found live: this was silently masked
        # under heavy CDC load because _get_source_schema's own MySQL
        # metadata connection would fail/timeout under contention and fall
        # back to schema=None (pure type inference, decimals stay strings,
        # later CAST steps handle them) -- once load dropped and schema
        # fetch started succeeding again, every batch touching a decimal
        # column started failing and retrying forever.
        if schema is not None:
            # Same root cause as the decimal case above, for every other
            # Arrow type that JSON has no native representation for:
            # datetime/date/time all arrive as plain strings too (e.g.
            # {"placed_at": "2026-08-29 00:57:10"}), and pyarrow's
            # from_pylist(schema=...) doesn't auto-parse those either.
            import decimal as _decimal
            import datetime as _dt
            for f in schema:
                if pa.types.is_decimal(f.type):
                    for row in rows:
                        v = row.get(f.name)
                        if isinstance(v, str):
                            try:
                                row[f.name] = _decimal.Decimal(v)
                            except _decimal.InvalidOperation:
                                pass  # leave as-is; from_pylist will raise a clear error
                elif pa.types.is_timestamp(f.type):
                    for row in rows:
                        v = row.get(f.name)
                        if isinstance(v, str):
                            try:
                                row[f.name] = _dt.datetime.fromisoformat(v)
                            except ValueError:
                                pass
                elif pa.types.is_date(f.type):
                    for row in rows:
                        v = row.get(f.name)
                        if isinstance(v, str):
                            try:
                                row[f.name] = _dt.date.fromisoformat(v)
                            except ValueError:
                                pass
                elif pa.types.is_time(f.type):
                    for row in rows:
                        v = row.get(f.name)
                        if isinstance(v, str):
                            try:
                                row[f.name] = _dt.time.fromisoformat(v)
                            except ValueError:
                                pass
                elif pa.types.is_string(f.type):
                    # MongoDB CDC events can carry a nested sub-document/array
                    # (e.g. an UPDATE to customers.address) for a field whose
                    # schema type is pa.string() (the "flatten nested to JSON
                    # string" convention used throughout this file) -- without
                    # this, pa.Table.from_pylist raises "ArrowTypeError:
                    # Expected bytes, got a 'dict' object" on any such event.
                    # orjson (C-implemented): ~5x faster than stdlib json on
                    # this path (see iceberg_writer._coerce_rows_to_decimal_columns'
                    # comment) — measured as the dominant convert-phase cost
                    # for any collection with dict/list-valued columns.
                    import orjson as _orjson
                    for row in rows:
                        v = row.get(f.name)
                        if isinstance(v, (dict, list)):
                            row[f.name] = _orjson.dumps(v, default=str).decode("utf-8")
                        elif type(v).__name__ == "ObjectId":
                            row[f.name] = str(v)

        arrow_tbl = pa.Table.from_pylist(rows, schema=schema) if schema is not None \
            else pa.Table.from_pylist(rows)
        with self._one, sandbox.engine(self.threads, self.memory_limit) as conn:
            return self._run(conn, arrow_tbl, steps)

    def _run(self, conn, arrow_tbl: pa.Table, steps: list[dict]) -> tuple[list[dict], dict, pa.Schema]:
        conn.register("rows_view", arrow_tbl)
        conn.execute("CREATE TABLE staging AS SELECT * FROM rows_view")
        child_tables: dict[str, list[dict]] = {}

        for step in steps:
            step_type = step.get("type")
            handler = self.STEP_HANDLERS.get(step_type)
            if handler is None:
                log.warning("Unknown transform step type: %s — skipping", step_type)
                continue
            try:
                result = handler(conn, step)
                if isinstance(result, dict) and "child_table" in result:
                    # json_flatten_child produces a named child table
                    child_tables[result["child_table_name"]] = result["child_table"]
            except Exception:
                log.exception("Transform step failed: %s", step)
                raise

        # Capture the transformed schema from DuckDB's staging table so
        # all-NULL columns retain their declared type (Fix A). Use
        # fetch_arrow_table() to avoid pandas round-tripping the types.
        arrow_out = conn.execute("SELECT * FROM staging").fetch_arrow_table()
        return arrow_out.to_pylist(), child_tables, arrow_out.schema


# ─── Transform step implementations ──────────────────────────────────────────

def _cast(expression: str, to_type: str) -> str:
    """A text with an offset, like 10:15:30+02:00, becomes a time in UTC. Since DuckDB 1.1 a plain cast drops the offset."""
    if to_type == "TIMESTAMP":
        expression = f"CAST({expression} AS TIMESTAMPTZ)"  # the engine runs in UTC, so a text without an offset stays as it is
    return f"CAST({expression} AS {to_type})"


def _apply_cast(conn, step, **_):
    """Type 1: Cast a column to a different SQL type."""
    col = _quoted(step["column"])
    to_type = _DUCK_TYPES.get(step.get("to_type", "string"), "VARCHAR")
    out = _quoted(step.get("output_column", step["column"]))
    if out == col:
        conn.execute(f"ALTER TABLE staging ALTER COLUMN {col} TYPE {to_type} USING {_cast(col, to_type)}")
    else:
        conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} {to_type}")
        conn.execute(f"UPDATE staging SET {out} = {_cast(col, to_type)}")


def _apply_string_op(conn, step, **_):
    """Type 2: String operations — upper, lower, trim, substring, replace, concat.

    v1.2.40 Finding C (§6f): column/output identifiers are validated against
    a strict regex (``_column``) so a malicious config value
    cannot break out of the identifier position. String-literal parameters
    (replace ``from``/``to``, concat ``suffix``, lpad/rpad ``pad``) are
    escaped via ``_sql_str_literal`` (single quotes doubled) so a value
    containing ``'`` cannot escape the string literal and inject SQL.
    """
    col = _column(step["column"])
    # Frontend sends 'op', some callers use 'operation' — handle both
    op = step.get("op") or step.get("operation", "trim")
    out = _column(step.get("output_column", step["column"]), "output_column")
    extra = step.get("params") or step.get("extra") or {}

    op_expr = {
        "upper":     f"upper({col})",
        "lower":     f"lower({col})",
        "trim":      f"trim({col})",
        "ltrim":     f"ltrim({col})",
        "rtrim":     f"rtrim({col})",
        # start/length are integers; coerce to int and validate >= 0 to
        # prevent non-numeric injection via the substring args.
        "substring": (f"substring({col}, "
                      f"{max(int(extra.get('start', 1)), 0)}, "
                      f"{max(int(extra.get('length', 255)), 0)})"),
        # from/to/suffix/pad are user-controlled strings -> escape.
        "replace":   f"replace({col}, {_sql_str_literal(extra.get('from', ''))}, "
                     f"{_sql_str_literal(extra.get('to', ''))})",
        "concat":    f"concat({col}, {_sql_str_literal(extra.get('suffix', ''))})",
        "lpad":      f"lpad({col}, {max(int(extra.get('length', 10)), 0)}, "
                     f"{_sql_str_literal(extra.get('pad', ' '))})",
        "rpad":      f"rpad({col}, {max(int(extra.get('length', 10)), 0)}, "
                     f"{_sql_str_literal(extra.get('pad', ' '))})",
    }.get(op, f"trim({col})")

    if out == col:
        conn.execute(f"UPDATE staging SET {col} = {op_expr}")
    else:
        conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} VARCHAR")
        conn.execute(f"UPDATE staging SET {out} = {op_expr}")


def _apply_math_op(conn, step, **_):
    """Type 3: Mathematical expression — arithmetic on numeric columns.

    v1.2.40 Finding C: column/output identifiers validated; the expression is
    checked by ``sandbox.checked``.
    """
    col = _column(step["column"])
    expression = sandbox.checked(conn, step.get("expression", col))
    out = _column(step.get("output_column", step["column"]), "output_column")
    dtype = _DUCK_TYPES.get(step.get("output_type", "double"), "DOUBLE")

    if out == col:
        conn.execute(f"UPDATE staging SET {col} = {expression}")
    else:
        conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} {dtype}")
        conn.execute(f"UPDATE staging SET {out} = {expression}")


def _apply_date_op(conn, step, **_):
    """Type 4: Date/time operations — extract parts, arithmetic, formatting.

    v1.2.22 Fix B2: cast the input column to TIMESTAMP before applying date
    functions — DuckDB's ``year()``/``month()``/etc. do not accept VARCHAR,
    so a string column would raise ``Binder Error: No function matches the
    given name and argument types 'year(VARCHAR)'``.

    v1.2.40 Finding C: column/output identifiers validated.
    """
    col = _column(step["column"])
    op = step.get("operation", "year")
    out = _column(step.get("output_column", f"{step['column']}_{op}"), "output_column")
    extra = step.get("extra", {})

    # Cast the source column to TIMESTAMP so every date function works
    # regardless of whether the source column is VARCHAR, DATE, or TIMESTAMP.
    col_ts = _cast(col, "TIMESTAMP")

    unit = str(extra.get("unit", "DAY"))
    if not unit.isascii() or not unit.isalpha():
        raise ValueError("the unit of a date step is a word like day or month")
    other = sandbox.checked(conn, extra["other"]) if op == "date_diff" and "other" in extra else col
    op_expr = {
        "year":        f"year({col_ts})",
        "month":       f"month({col_ts})",
        "day":         f"dayofmonth({col_ts})",
        "hour":        f"hour({col_ts})",
        "minute":      f"minute({col_ts})",
        "epoch":       f"epoch({col_ts})",
        "date_format": f"strftime({_sql_str_literal(extra.get('format', '%Y-%m-%d'))}, {col_ts})",
        "date_add":    f"{col_ts} + INTERVAL {_sql_str_literal(extra.get('value', 1))} {unit}",
        "date_diff":   f"datediff('{unit}', {_cast(other, 'TIMESTAMP')}, {col_ts})",
    }.get(op, f"year({col_ts})")

    conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} VARCHAR")
    conn.execute(f"UPDATE staging SET {out} = CAST({op_expr} AS VARCHAR)")


def _apply_json_extract(conn, step, **_):
    """Type 5: Extract a single field from a JSON string column."""
    col = _quoted(step["column"])
    # Frontend sends 'json_path', engine spec uses 'path' — handle both
    path = _sql_str_literal(step.get("json_path") or step.get("path", "$.value"))
    out = _quoted(step.get("output_column", f"{step['column']}_extracted"))
    as_type = step.get("output_type", "string")
    duck_type = _DUCK_TYPES.get(as_type, "VARCHAR")

    conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} {duck_type}")
    if duck_type == "VARCHAR":
        conn.execute(f"UPDATE staging SET {out} = json_extract_string({col}, {path})")
    else:
        conn.execute(f"UPDATE staging SET {out} = {_cast(f'json_extract({col}, {path})', duck_type)}")


def _apply_json_flatten_inline(conn, step, **_):
    """Type 6: Flatten JSON object into multiple columns on the same row."""
    col = _quoted(step["column"])
    schema = step.get("json_schema", {})   # {"field_name": "type"}
    output_columns = step.get("output_columns", {})  # optional rename map

    for field, dtype in schema.items():
        out_col = _quoted(output_columns.get(field, f"{step['column']}_{field}"))
        path = _sql_str_literal(f"$.{field}")
        duck_type = _DUCK_TYPES.get(dtype, "VARCHAR")
        conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out_col} {duck_type}")
        if duck_type == "VARCHAR":
            conn.execute(f"UPDATE staging SET {out_col} = json_extract_string({col}, {path})")
        else:
            conn.execute(f"UPDATE staging SET {out_col} = {_cast(f'json_extract({col}, {path})', duck_type)}")


def _apply_json_flatten_child(conn, step, **_):
    """
    Type 7: Explode JSON array into a separate child table.
    Returns child rows separately — caller writes them to a different destination table.

    v1.2.22 Fix B2: the previous code used
    ``unnest(from_json(parent.{col}, '[]'))`` which raised
    ``Binder Error: Too many values in array of JSON structure`` because
    the ``'[]'`` type hint tells DuckDB the JSON is an empty array, not a
    list of values. We now parse the JSON as a JSON array and use
    ``json_array_elements`` (or ``unnest`` on the parsed array) which
    correctly explodes each element.
    """
    col = _quoted(step["column"])
    child_table_name = step.get("child_table", f"{step['column']}_items")
    pk_col = step.get("parent_pk", "id")

    # Parse the JSON string as a JSON array, then cast to JSON[] and unnest.
    # `json_extract(col, '$')` returns a JSON-typed value; casting it to
    # `JSON[]` gives a list that `unnest()` can explode. Items come out as
    # JSON-quoted strings (e.g. `'"a"'`) so we unquote string elements via
    # `json_extract_string(item, '$')` when the item is a JSON string.
    child_rows = conn.execute(f"""
        SELECT
            parent.{_quoted(pk_col)} AS {_quoted(f'parent_{pk_col}')},
            CASE
                WHEN json_type(unnest(CAST(json_extract(parent.{col}, '$') AS JSON[]))) = 'VARCHAR'
                THEN json_extract_string(unnest(CAST(json_extract(parent.{col}, '$') AS JSON[])), '$')
                ELSE CAST(unnest(CAST(json_extract(parent.{col}, '$') AS JSON[])) AS VARCHAR)
            END AS item
        FROM staging AS parent
        WHERE parent.{col} IS NOT NULL AND parent.{col} != 'null'
    """).fetch_arrow_table().to_pylist()

    return {"child_table": child_rows, "child_table_name": child_table_name}


def _apply_mask(conn, step, **_):
    """Type 8: Data masking — last4, hash (SHA-256), or full null."""
    col = _quoted(step["column"])
    strategy = step.get("strategy", "last4")
    out = _quoted(step.get("output_column", step["column"]))

    if strategy == "last4":
        expr = f"""
            CASE
                WHEN length({col}) > 4
                THEN repeat('*', length({col}) - 4) || right({col}, 4)
                ELSE {col}
            END
        """
    elif strategy == "hash":
        # v1.2.22 Fix B2: DuckDB's sha256() takes VARCHAR (not BLOB) and
        # returns a hex VARCHAR. The old `sha256({col}::BLOB)::VARCHAR`
        # raised ``Binder Error: No function matches 'sha256(BLOB)'``.
        expr = f"sha256({col}::VARCHAR)::VARCHAR"
    elif strategy == "keyed_hash":
        expr = keyed_hash.expression(col)
    elif strategy == "token":
        expr = tokens.expression(conn, col)
    elif strategy == "null":
        expr = "NULL"
    elif strategy == "first4":
        expr = f"""
            CASE
                WHEN length({col}) > 4
                THEN left({col}, 4) || repeat('*', length({col}) - 4)
                ELSE {col}
            END
        """
    elif strategy == "email":
        # user@domain.com → u***@domain.com
        expr = f"""
            CASE
                WHEN {col} LIKE '%@%'
                THEN substring({col}, 1, 1) || '***' || substring({col}, strpos({col}, '@'))
                ELSE repeat('*', length({col}))
            END
        """
    else:
        expr = "NULL"

    if out == col:
        conn.execute(f"UPDATE staging SET {col} = {expr}")
    else:
        conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} VARCHAR")
        conn.execute(f"UPDATE staging SET {out} = {expr}")


def _apply_expression(conn, step, **_):
    """Type 9: one SQL expression on the columns of a row.

    ``sandbox.checked`` lets only the functions of ``expression_functions.json`` pass. Operators can restrict
    it further with ``FUSION_EXPRESSION_ALLOWLIST``, a semicolon-separated list of permitted substrings: an
    expression that contains none of them is refused.
    """
    expr = step["expression"]
    out = _column(step.get("output_column", "expr_result"), "output_column")
    dtype = _DUCK_TYPES.get(step.get("output_type", "string"), "VARCHAR")

    allowlist = os.environ.get("FUSION_EXPRESSION_ALLOWLIST", "").strip()
    if allowlist:
        allowed = [a.strip() for a in allowlist.split(";") if a.strip()]
        if not any(a in expr for a in allowed):
            raise ValueError(
                f"expression step rejected: expression does not match any "
                f"allowlisted substring (FUSION_EXPRESSION_ALLOWLIST). "
                f"Allowlist: {allowed}"
            )

    checked = sandbox.checked(conn, expr)
    conn.execute(f"ALTER TABLE staging ADD COLUMN IF NOT EXISTS {out} {dtype}")
    conn.execute(f"UPDATE staging SET {out} = {_cast(checked, dtype) if dtype == 'TIMESTAMP' else checked}")


def _apply_udf(conn, step, **_):
    """Type 10: Python code from a registry that the control plane never had. It would run without any lock."""
    raise ValueError("steps with functions of your own (udf) are not supported; use an expression step")
