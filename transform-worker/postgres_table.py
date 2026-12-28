"""One PostgreSQL table that a connection writes: its columns, and replacing rows by key.

Values travel as text and are cast to the type the column has in the destination, so a table
that existed before keeps its own types.
"""
from __future__ import annotations

import base64
import hashlib
import io
import json
import re
from typing import Any, Callable, Dict, List, Optional, Sequence, Tuple

import psycopg2
from psycopg2 import errors, sql
from psycopg2.extras import execute_values

ROWS_PER_STATEMENT = 1000
NOT_WRITTEN = "the row was not written"

_TYPES = {
    "boolean": "boolean", "int": "integer", "long": "bigint", "float": "real", "double": "double precision",
    "date": "date", "time": "time", "timestamp": "timestamp", "timestamptz": "timestamptz", "string": "text",
    "binary": "bytea", "struct": "jsonb", "list": "jsonb",
}

Key = Tuple[str, ...]
Row = Dict[str, Any]
SetAside = Callable[[Key, str], None]


def pg_type(column: Dict[str, Any]) -> str:
    """The PostgreSQL type for a column as it is registered in ``table_schemas``."""
    if column["type"] == "decimal":
        return f"numeric({int(column['precision'])},{int(column['scale'])})"
    return _TYPES[column["type"]]


def cast_type(column_type: str) -> str:
    """An explicit cast to varchar(n) cuts the text off, an assignment refuses it."""
    return "text" if column_type.startswith("character") else column_type


def as_text(value: Any, column_type: str) -> Optional[str]:
    if value is None:
        return None
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (dict, list)):
        return json.dumps(value, ensure_ascii=False)
    if isinstance(value, (bytes, bytearray)):
        return "\\x" + bytes(value).hex()
    if column_type == "bytea":
        return "\\x" + base64.b64decode(value, validate=True).hex()
    return str(value)


def key_in(row: Row, keys: Sequence[str]) -> Key:
    values = [row.get(k) for k in keys]
    if None in values:
        raise RuntimeError("a change has an empty key column")
    return tuple(json.dumps(v, sort_keys=True) if isinstance(v, (dict, list)) else str(as_text(v, "")) for v in values)


def key_hash(key: Key) -> str:
    return hashlib.blake2b(json.dumps(key).encode(), digest_size=8).hexdigest()


def refusal(exc: Exception) -> str:
    """Why PostgreSQL refused a row, without the row's values: they stand in quotes, or in the rest of the message."""
    text = getattr(getattr(exc, "diag", None), "message_primary", None) or type(exc).__name__
    return re.sub(r'"[^"]*("|$)', "a value", text, flags=re.S) if isinstance(exc, psycopg2.DataError) else text


class Table:
    def __init__(self, cur, schema: str, name: str, keys: Sequence[str], wanted: Dict[str, str]):
        """``wanted``: column names and types. Creates the table or adds columns where needed."""
        self.keys = list(keys)
        self.ident = sql.Identifier(schema, name)
        self.ref = f"{schema}.{name}"
        self.types = self._read_types(cur)
        if not self.types:
            self._create(cur, schema, wanted)
        for column, kind in wanted.items():
            if column not in self.types:
                cur.execute(sql.SQL("ALTER TABLE {} ADD COLUMN IF NOT EXISTS {} {}").format(self.ident, sql.Identifier(column), sql.SQL(kind)))
        self.types = self._read_types(cur)
        missing = [k for k in self.keys if k not in self.types]
        if missing:
            raise RuntimeError(f"{self.ref} has no column {', '.join(missing)}, which is a key of its rows")
        self.unique = self._has_unique_key(cur)

    def _read_types(self, cur) -> Dict[str, str]:
        cur.execute("SELECT attname, format_type(atttypid, atttypmod) FROM pg_attribute "
                    "WHERE attrelid = to_regclass(%s) AND attnum > 0 AND NOT attisdropped", (self.ident.as_string(cur),))
        return dict(cur.fetchall())

    def _create(self, cur, schema: str, wanted: Dict[str, str]) -> None:
        cur.execute("SELECT to_regnamespace(%s) IS NULL", (sql.Identifier(schema).as_string(cur),))
        if cur.fetchone()[0]:
            cur.execute("SAVEPOINT new_schema")
            try:
                cur.execute(sql.SQL("CREATE SCHEMA IF NOT EXISTS {}").format(sql.Identifier(schema)))
            except (errors.UniqueViolation, errors.DuplicateSchema):  # another connection made it at the same moment
                cur.execute("ROLLBACK TO SAVEPOINT new_schema")
        columns = [sql.SQL("{} {}").format(sql.Identifier(c), sql.SQL(t)) for c, t in wanted.items()]
        columns.append(sql.SQL("PRIMARY KEY ({})").format(self._names(self.keys)))
        cur.execute(sql.SQL("CREATE TABLE IF NOT EXISTS {} ({})").format(self.ident, sql.SQL(", ").join(columns)))

    def _has_unique_key(self, cur) -> bool:
        cur.execute("SELECT (SELECT array_agg(a.attname::text) FROM pg_attribute a WHERE a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)) "
                    "FROM pg_index i WHERE i.indrelid = to_regclass(%s) AND i.indisunique AND i.indimmediate AND i.indpred IS NULL "
                    "AND i.indexprs IS NULL AND i.indnatts = i.indnkeyatts", (self.ident.as_string(cur),))
        return any(sorted(names) == sorted(self.keys) for (names,) in cur.fetchall())

    @staticmethod
    def _names(columns: Sequence[str]) -> sql.Composable:
        return sql.SQL(", ").join(map(sql.Identifier, columns))

    def truncate(self, cur) -> None:
        cur.execute(sql.SQL("TRUNCATE TABLE {}").format(self.ident))

    def delete(self, cur, keys: List[Key]) -> None:
        if not keys:
            return
        names = [sql.Identifier(f"k{i}") for i in range(len(self.keys))]
        same = [sql.SQL("t.{} = v.{}").format(sql.Identifier(k), n) for k, n in zip(self.keys, names)]
        statement = sql.SQL("DELETE FROM {} AS t USING (VALUES %s) AS v ({}) WHERE {}").format(
            self.ident, sql.SQL(", ").join(names), sql.SQL(" AND ").join(same))
        execute_values(cur, statement.as_string(cur), keys, self._template(self.keys), ROWS_PER_STATEMENT)

    # ------------------------------------------------------------------ many rows at once
    def copy_new(self, cur, columns: Sequence[str], lines: bytes) -> bool:
        """Adds rows that are probably new. False, and nothing written, when one of them was there."""
        cur.execute("SAVEPOINT new_rows")
        try:
            self._copy(cur, self.ident, columns, lines)
        except errors.UniqueViolation:
            cur.execute("ROLLBACK TO SAVEPOINT new_rows")
            return False
        cur.execute("RELEASE SAVEPOINT new_rows")
        return True

    def replace(self, cur, columns: Sequence[str], parts: Sequence[Tuple[bytes, bytes]], arrived: Optional[sql.Composable] = None) -> None:
        """Replaces and deletes rows by key. ``parts``: rows, and keys to delete with "true" after them,
        in the order in which they were changed. ``arrived``: a table that gets the keys of the rows. The table must have a unique key."""
        new, gone = sql.Identifier("pg_temp", "dcraft_new_rows"), sql.Identifier("dcraft_gone")
        kinds = [sql.SQL("{} {}").format(sql.Identifier(c), sql.SQL(cast_type(self.types[c]))) for c in columns]
        cur.execute(sql.SQL("CREATE TEMPORARY TABLE dcraft_new_rows ({}, {} boolean NOT NULL DEFAULT false) ON COMMIT DROP").format(sql.SQL(", ").join(kinds), gone))
        for lines, keys in parts:
            if lines:
                self._copy(cur, new, columns, lines)
            if keys:
                self._copy(cur, new, [*self.keys, "dcraft_gone"], keys)
        same = lambda a, b: sql.SQL(" AND ").join(sql.SQL("{0}.{2} = {1}.{2}").format(sql.SQL(a), sql.SQL(b), sql.Identifier(k)) for k in self.keys)  # noqa: E731
        some_gone = any(keys for _, keys in parts)
        if len(parts) > 1:  # inside a part every key is there once; the rows lie in the order in which they came
            cur.execute(sql.SQL("DELETE FROM {} AS a USING {} AS b WHERE {} AND a.ctid < b.ctid").format(new, new, same("a", "b")))
        cur.execute(sql.SQL("ANALYZE {}").format(new))
        if some_gone:
            cur.execute(sql.SQL("DELETE FROM {} AS t USING {} AS n WHERE n.{} AND {}").format(self.ident, new, gone, same("t", "n")))
            cur.execute(sql.SQL("DELETE FROM {} WHERE {}").format(new, gone))
        cur.execute(sql.SQL("SELECT count(*) FROM {}").format(new))
        left = cur.fetchone()[0]
        others = [c for c in columns if c not in self.keys]
        there = 0
        if others and left:
            values = sql.SQL(", ").join(sql.SQL("{0} = n.{0}").format(sql.Identifier(c)) for c in others)
            cur.execute(sql.SQL("UPDATE {} AS t SET {} FROM {} AS n WHERE {}").format(self.ident, values, new, same("t", "n")))
            there = cur.rowcount
        if there < left:
            cur.execute(sql.SQL("INSERT INTO {} ({}) SELECT {} FROM {} AS n WHERE NOT EXISTS (SELECT 1 FROM {} AS t WHERE {})").format(
                self.ident, self._names(columns), self._names(columns), new, self.ident, same("t", "n")))
        if arrived is not None:
            cur.execute(sql.SQL("INSERT INTO {} SELECT {} FROM {}").format(arrived, self._names(self.keys), new))
        cur.execute(sql.SQL("DROP TABLE {}").format(new))  # the next table of this transaction uses the same name

    def _copy(self, cur, into: sql.Composable, columns: Sequence[str], lines: bytes) -> None:
        cur.copy_expert(sql.SQL("COPY {} ({}) FROM STDIN WITH (ENCODING 'UTF8')").format(into, self._names(columns)), io.BytesIO(lines), 1 << 20)

    def upsert(self, cur, columns: Sequence[str], rows: Dict[Key, Row], set_aside: SetAside) -> None:
        """Replaces the rows. A value that does not fit is left empty, and the row's original is set aside."""
        items = list(rows.items())
        for start in range(0, len(items), ROWS_PER_STATEMENT):
            part = items[start:start + ROWS_PER_STATEMENT]
            if self._try(cur, columns, [row for _, row in part]) is None:
                continue
            for key, row in part:
                error = self._try(cur, columns, [row])
                if error is None:
                    continue
                misfits = [c for c in columns if c not in self.keys and not self._fits(cur, c, row.get(c))]
                kept = self._try(cur, columns, [{**row, **dict.fromkeys(misfits)}]) is None if misfits else False
                done = f"left empty: {', '.join(misfits)}" if kept else NOT_WRITTEN
                set_aside(key, f"{self.ref}: {done}: {error}")

    def _try(self, cur, columns: Sequence[str], rows: List[Row]) -> Optional[str]:
        """Writes the rows, or nothing. Returns why the destination refused their content."""
        cur.execute("SAVEPOINT part")
        try:
            values = [tuple(as_text(row.get(c), self.types[c]) for c in columns) for row in rows]
            if not self.unique:
                self.delete(cur, [tuple(str(as_text(row.get(k), self.types[k])) for k in self.keys) for row in rows])
            execute_values(cur, self._insert(cur, columns), values, self._template(columns), ROWS_PER_STATEMENT)
        except (psycopg2.DataError, psycopg2.IntegrityError, ValueError) as exc:
            cur.execute("ROLLBACK TO SAVEPOINT part")
            return refusal(exc)
        cur.execute("RELEASE SAVEPOINT part")
        return None

    def _insert(self, cur, columns: Sequence[str]) -> str:
        statement = sql.SQL("INSERT INTO {} ({}) VALUES %s").format(self.ident, self._names(columns))
        if self.unique:
            others = [sql.SQL("{0} = EXCLUDED.{0}").format(sql.Identifier(c)) for c in columns if c not in self.keys]
            action = sql.SQL("UPDATE SET ") + sql.SQL(", ").join(others) if others else sql.SQL("NOTHING")
            statement += sql.SQL(" ON CONFLICT ({}) DO {}").format(self._names(self.keys), action)
        return statement.as_string(cur)

    def _template(self, columns: Sequence[str]) -> str:
        return "(" + ", ".join(f"%s::{cast_type(self.types[c])}" for c in columns) + ")"

    def _fits(self, cur, column: str, value: Any) -> bool:
        longest = re.fullmatch(r"character(?: varying)?\((\d+)\)", self.types[column])
        if longest and value is not None and len(str(value)) > int(longest[1]):
            return False
        cur.execute("SAVEPOINT one")
        try:
            cur.execute(f"SELECT %s::{self.types[column]}", (as_text(value, self.types[column]),))
            cur.execute("RELEASE SAVEPOINT one")
            return True
        except (psycopg2.DataError, ValueError):
            cur.execute("ROLLBACK TO SAVEPOINT one")
            return False
