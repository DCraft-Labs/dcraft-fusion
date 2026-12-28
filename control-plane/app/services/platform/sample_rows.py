"""A few rows of a source table, in the form contract/README.md gives values, for the preview of transform steps.

Connectors of the ``connect`` service read their own sample. PostgreSQL, MySQL, MariaDB and MongoDB
are asked here, and their values are written as cdc-worker-rust writes them (``postgres/value.rs``,
``mysql/value.rs``, ``mongo_oplog``). Everything is read only and has a time limit.
"""
from __future__ import annotations

import base64
import json
import logging
import math
from contextlib import contextmanager
from datetime import datetime
from typing import Any, Dict, Iterator, List, NamedTuple, Optional, Tuple

from app import connectors
from app.models.source_destination import Source
from app.services.platform import connect_settings, mongo_options
from app.utils import db_tls, ssh_tunnel
from app.utils.db_tester import pg_address

log = logging.getLogger(__name__)

SECONDS = 15
MOST_BYTES = 2_000_000


class NoSample(Exception):
    """Why no rows could be read, for the person who asked."""


class Sample(NamedTuple):
    columns: List[Dict[str, Any]]  # name, type, and for decimals precision and scale
    keys: List[str]
    rows: List[Dict[str, Any]]
    complete: bool = True  # False: the time was over before as many rows as asked were there


def read(source: Source, schema: str, table: str, limit: int, keys: List[str], cursor: Optional[str] = None) -> Sample:
    kind = (source.connector_definition.connector_type or "").lower()
    connector = connectors.find("source", kind)
    if connector is not None:
        out = connect_settings.ask("/v1/sample", {
            "category": "source", "connector_type": kind, "settings": connect_settings.unseal(connect_settings.of(source.config)),
            "table": {"schema": schema, "name": table, "keys": keys, "cursor_field": cursor or ""}, "limit": limit})
        return Sample(out["columns"], out["keys"], out["rows"], bool(out["complete"]))
    reader = {"postgres": _postgres, "postgresql": _postgres, "mysql": _mysql, "mariadb": _mysql, "mongodb": _mongodb}.get(kind)
    if reader is None:
        raise NoSample("No sample can be read from this kind of source.")
    try:
        found = reader(source, schema, table, limit)
    except NoSample:
        raise
    except Exception as exc:  # the driver's text can hold the login
        log.warning("no sample of source %s: %s", source.source_id, type(exc).__name__)
        raise NoSample("The source did not give a sample. Test the connection of the source, and check that its login may read this table.") from exc
    return found._replace(rows=_fit(found.rows))


def _fit(rows: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    """As many rows as go through the workers in one message."""
    size = 0
    for at, row in enumerate(rows):
        size += len(json.dumps(row))
        if at and size > MOST_BYTES:
            return rows[:at]
    return rows


@contextmanager
def _login(source: Source) -> Iterator[Tuple[str, int, str]]:
    from app.api.sources import _decrypt_password

    standard = {"mysql": 3306, "mariadb": 3306, "mongodb": 27017}.get(source.connector_definition.connector_type, 5432)
    with ssh_tunnel.source_tunnel(source.ssh_config, source.host, source.port or standard) as (host, port):
        yield host, port, _decrypt_password(source.password_encrypted) if source.password_encrypted else ""


def _decimal(precision: Optional[int], scale: Optional[int]) -> Dict[str, Any]:
    if precision and 0 < precision <= 38 and 0 <= (scale or 0) <= precision:
        return {"type": "decimal", "precision": precision, "scale": scale or 0}
    return {"type": "string"}


# ---------------------------------------------------------------- PostgreSQL
_PG = {16: "boolean", 21: "int", 23: "int", 20: "long", 26: "long", 700: "float", 701: "double", 1082: "date", 1083: "time", 1114: "timestamp", 1184: "timestamptz", 17: "binary"}

_PG_COLUMNS = """
WITH RECURSIVE base AS (
  SELECT a.attnum, a.attname, t.oid, t.typtype, t.typbasetype, CASE WHEN a.atttypmod >= 0 THEN a.atttypmod ELSE t.typtypmod END AS mod, a.atttypid AS outer_oid
  FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
  WHERE a.attrelid = %s AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = ''
  UNION ALL
  SELECT b.attnum, b.attname, t.oid, t.typtype, t.typbasetype, CASE WHEN b.mod >= 0 THEN b.mod ELSE t.typtypmod END, b.outer_oid
  FROM base b JOIN pg_catalog.pg_type t ON t.oid = b.typbasetype WHERE b.typtype = 'd')
SELECT attname, oid, mod, outer_oid FROM base WHERE typtype <> 'd' ORDER BY attnum"""


def _postgres(source: Source, schema: str, table: str, limit: int) -> Sample:
    import psycopg2
    from psycopg2 import extensions, sql

    schema = schema or "public"
    with _login(source) as (host, port, password), db_tls.postgres(source.ssl_enabled, source.ssl_config) as tls:
        conn = psycopg2.connect(**pg_address(source.host, host, port), dbname=source.database_name, user=source.username, password=password, connect_timeout=10,
                                application_name="dcraft-sample", **tls)
        try:
            conn.set_session(readonly=True)
            with conn.cursor() as cur:
                cur.execute(f"SET statement_timeout = '{SECONDS}s'; SET lock_timeout = '5s'; SET DateStyle = 'ISO, YMD'; SET IntervalStyle = 'postgres'; "
                            "SET TimeZone = 'UTC'; SET bytea_output = 'hex'; SET extra_float_digits = 3; SET row_security = off")
                cur.execute("SELECT c.oid, c.relkind FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace "
                            "WHERE n.nspname = %s AND c.relname = %s AND c.relkind IN ('r', 'p')", (schema, table))
                found = cur.fetchone()
                if found is None:
                    raise NoSample(f"There is no table {schema}.{table} at the source.")
                cur.execute(_PG_COLUMNS, (found[0],))
                described = cur.fetchall()
                cur.execute("SELECT a.attname FROM pg_catalog.pg_index i CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, place) "
                            "JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum "
                            "WHERE i.indrelid = %s AND i.indisprimary AND k.place <= i.indnkeyatts ORDER BY k.place", (found[0],))
                keys = [k for (k,) in cur.fetchall()]
                columns = [{"name": name, **_pg_type(oid, mod)} for name, oid, mod, _ in described]
                # The text of the server, as the worker reads it, and not what the driver makes of it
                extensions.register_type(extensions.new_type(tuple({o for _, *some in described for o in (some[0], some[2])}), "AS_TEXT", lambda v, _: v), cur)
                cur.execute(sql.SQL("SELECT {} FROM {} {} LIMIT %s").format(
                    sql.SQL(", ").join(sql.Identifier(c["name"]) for c in columns), sql.SQL("" if found[1] == "p" else "ONLY"), sql.Identifier(schema, table)), (limit,))
                rows = [{c["name"]: _pg_value(v, c["type"]) for c, v in zip(columns, row)} for row in cur.fetchall()]
        finally:
            conn.close()
    return Sample(columns, keys, rows)


def _pg_type(oid: int, mod: int) -> Dict[str, Any]:
    if oid == 1700:
        scale = (((mod - 4) & 0x7FF) ^ 1024) - 1024
        return _decimal((mod - 4) >> 16 & 0xFFFF, scale) if mod >= 4 else {"type": "string"}
    return {"type": _PG.get(oid, "string")}


def _pg_value(text: Optional[str], kind: str) -> Any:
    if text is None or kind in ("string", "decimal", "date"):
        return text
    if kind == "boolean":
        return text == "t"
    if kind in ("int", "long"):
        return int(text)
    if kind in ("float", "double"):
        return number if math.isfinite(number := float(text)) else text
    if kind == "binary":
        return base64.b64encode(bytes.fromhex(text[2:])).decode()
    if kind == "time":
        return _six(text)
    plain = text.removesuffix("+00") if kind == "timestamptz" else text
    day, space, time = plain.partition(" ")
    if not space or " " in time or kind == "timestamptz" and plain == text:
        return text  # infinity, or a year before Christ
    return f"{day}T{_six(time)}{'Z' if kind == 'timestamptz' else ''}"


def _six(time: str) -> str:
    seconds, _, fraction = time.partition(".")
    return f"{seconds}.{fraction:0<6}"


# ---------------------------------------------------------------- MySQL and MariaDB
_MY = {"float": "float", "double": "double", "real": "double", "date": "date", "time": "time", "datetime": "timestamp", "timestamp": "timestamptz", "year": "int"}
_MY_TEXT = ("enum", "set", "json", "uuid", "inet4", "inet6")


def _mysql(source: Source, schema: str, table: str, limit: int) -> Sample:
    from pymysql.converters import conversions

    schema = schema or source.database_name
    with _login(source) as (host, port, password):
        conn = db_tls.mysql_connect(source.ssl_enabled, source.ssl_config, host=host, port=port, user=source.username, password=password,
                                    connect_timeout=10, read_timeout=SECONDS + 5, charset="utf8mb4",
                                    conv={k: v for k, v in conversions.items() if not isinstance(k, int)})  # values stay text
        try:
            with conn.cursor() as cur:
                cur.execute("SET SESSION time_zone = '+00:00'")
                cur.execute("SET SESSION TRANSACTION READ ONLY")
                cur.execute("SELECT COLUMN_NAME, LOWER(DATA_TYPE), LOWER(COLUMN_TYPE), CHARACTER_SET_NAME, NUMERIC_PRECISION, NUMERIC_SCALE, COLUMN_KEY "
                            "FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s ORDER BY ORDINAL_POSITION", (schema, table))
                described = cur.fetchall()
                if not described:
                    raise NoSample(f"There is no table {schema}.{table} at the source, or its login may not read it.")
                cur.execute("SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s AND INDEX_NAME = 'PRIMARY' ORDER BY SEQ_IN_INDEX",
                            (schema, table))
                keys = [k for (k,) in cur.fetchall()]
                columns = [{"name": name, **_my_type(kind, full, charset, precision, scale)} for name, kind, full, charset, precision, scale, _ in described]
                names = ", ".join(_tick(c["name"]) for c in columns)
                cur.execute(f"SELECT {names} FROM {_tick(schema)}.{_tick(table)} LIMIT %s", (limit,))  # noqa: S608 - the names are quoted
                rows = [{c["name"]: _my_value(v, d[1], c["type"]) for c, d, v in zip(columns, described, row)} for row in cur.fetchall()]
        finally:
            conn.close()
    return Sample(columns, keys, rows)


def _tick(name: str) -> str:
    return "`" + name.replace("`", "``") + "`"


def _my_type(kind: str, full: str, charset: Optional[str], precision: Optional[str], scale: Optional[str]) -> Dict[str, Any]:
    big, unsigned = kind == "bigint", "unsigned" in full
    bits = int(precision or 1) if kind == "bit" else 0
    if kind in ("decimal", "numeric"):
        return _decimal(int(precision or 10), int(scale or 0))
    if big and unsigned or bits == 64:
        return {"type": "decimal", "precision": 20, "scale": 0}
    if big or kind in ("int", "integer") and unsigned or bits > 1:
        return {"type": "long"}
    if kind in ("tinyint", "smallint", "mediumint", "int", "integer"):
        return {"type": "int"}
    if kind == "bit":
        return {"type": "boolean"}
    if kind in _MY:
        return {"type": _MY[kind]}
    return {"type": "string" if kind in _MY_TEXT or charset and charset != "binary" else "binary"}


def _my_value(value: Any, kind: str, declared: str) -> Any:
    if value is None:
        return None
    if kind == "bit":
        number = int.from_bytes(value, "big")
        return number == 1 if declared == "boolean" else number
    if declared == "binary":
        return base64.b64encode(value if isinstance(value, bytes) else value.encode()).decode()
    text = value.decode("utf-8", "replace") if isinstance(value, bytes) else value
    if kind == "json":
        return json.dumps(json.loads(text), sort_keys=True, ensure_ascii=False, separators=(",", ":"))
    if declared in ("int", "long"):
        return int(text)
    if declared in ("float", "double"):
        return float(text)
    if declared == "time":
        return _six(text)
    if declared in ("timestamp", "timestamptz"):
        day, _, time = text.partition(" ")
        return f"{day}T{_six(time)}{'Z' if declared == 'timestamptz' else ''}"
    return text


# ---------------------------------------------------------------- MongoDB
def _mongodb(source: Source, schema: str, table: str, limit: int) -> Sample:
    from bson.codec_options import CodecOptions, DatetimeConversion

    database = schema or source.database_name
    with _login(source) as (host, port, password):
        with _mongo_client(source, host, port, password) as client:
            found = client.get_database(database, codec_options=CodecOptions(tz_aware=False, datetime_conversion=DatetimeConversion.DATETIME_AUTO))
            if not found.list_collection_names(filter={"name": table}):
                raise NoSample(f"There is no collection {database}.{table} at the source.")
            documents = list(found[table].find({}, limit=limit).max_time_ms(SECONDS * 1000))
    types: Dict[str, str] = {}
    for document in documents:
        for name, value in document.items():
            if value is not None and name not in types:
                types[name] = _bson_type(value)
    return Sample([{"name": n, "type": t} for n, t in types.items()], ["_id"], [{n: _bson_value(v) for n, v in d.items()} for d in documents])


@contextmanager
def _mongo_client(source: Source, host: str, port: int, password: str) -> Iterator[Any]:
    with mongo_options.client(host, port, source.database_name, source.username, password, source.config,
                              ssh_tunnel.is_wanted(source.ssh_config), source.ssl_enabled, source.ssl_config) as client:
        yield client


def _bson_type(value: Any) -> str:
    for kinds, name in ((bool, "boolean"), (int, "long"), (float, "double"), (datetime, "timestamptz"), (bytes, "binary"), (dict, "struct"), (list, "list")):
        if isinstance(value, kinds):
            return name
    return "timestamptz" if type(value).__name__ == "DatetimeMS" else "string"


def _bson_value(value: Any) -> Any:
    from bson import Regex, Timestamp

    if value is None or isinstance(value, (bool, int, str)):
        return value
    if isinstance(value, float):
        return value if math.isfinite(value) else None
    if isinstance(value, datetime):
        text = value.isoformat(timespec="milliseconds" if value.microsecond else "seconds")
        return (text.rstrip("0") if value.microsecond else text) + "Z"
    if isinstance(value, bytes):
        return base64.b64encode(value).decode()
    if isinstance(value, dict):
        return {k: _bson_value(v) for k, v in value.items()}
    if isinstance(value, list):
        return [_bson_value(v) for v in value]
    if isinstance(value, Timestamp):
        return f"{value.time}.{value.inc}"
    return value.pattern if isinstance(value, Regex) else str(value)
