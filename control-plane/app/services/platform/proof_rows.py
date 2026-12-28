"""Rows of a source by their key, in the form contract/README.md gives values, to send them to a copy again.

Values are written by the same code as the preview's sample (``sample_rows.py``), which writes them
as cdc-worker-rust does. Everything is read only and has a time limit.
"""
from __future__ import annotations

import base64
import logging
from decimal import Decimal, InvalidOperation
from typing import Any, Dict, List, Sequence, Set

from app.models.source_destination import Source
from app.services.platform import sample_rows as form
from app.services.platform.privacy_proof import ENGINES, source_kind
from app.utils import db_tls
from app.utils.db_tester import pg_address

log = logging.getLogger(__name__)

SECONDS = 30
Row = Dict[str, Any]


class NoRows(Exception):
    """Why the rows could not be read, for people."""


def read(source: Source, schema: str, table: str, keys: List[str], wanted: List[List[Any]], binary: Set[str]) -> List[Row]:
    """``wanted``: a value for each key column, as text that the database reads as this value."""
    if not wanted:
        return []
    reader = {"postgres": _postgres, "mysql": _mysql, "mongodb": _mongodb}[ENGINES[source_kind(source)]]
    wanted = [[base64.b64decode(v) if k in binary and isinstance(v, str) and not v.startswith("\\x") else v for k, v in zip(keys, row)] for row in wanted]
    try:
        return reader(source, schema, table, keys, wanted)
    except NoRows:
        raise
    except Exception as exc:  # the driver's text can hold the login or a row
        log.warning("rows of source %s were not read: %s", source.source_id, type(exc).__name__)
        raise NoRows("The source did not give the rows. Test the connection of the source, and check that its login may read this table") from exc


def _postgres(source: Source, schema: str, table: str, keys: List[str], wanted: List[List[Any]]) -> List[Row]:
    import psycopg2
    from psycopg2 import extensions, sql

    schema = schema or "public"
    with form._login(source) as (host, port, password), db_tls.postgres(source.ssl_enabled, source.ssl_config) as tls:
        conn = psycopg2.connect(**pg_address(source.host, host, port), dbname=source.database_name, user=source.username, password=password, connect_timeout=10,
                                application_name="dcraft-repair", **tls)
        try:
            conn.set_session(readonly=True)
            with conn.cursor() as cur:
                cur.execute(f"SET statement_timeout = '{SECONDS}s'; SET lock_timeout = '5s'; SET DateStyle = 'ISO, YMD'; SET IntervalStyle = 'postgres'; "
                            "SET TimeZone = 'UTC'; SET bytea_output = 'hex'; SET extra_float_digits = 3; SET row_security = off")
                cur.execute("SELECT pg_is_in_recovery()")
                if cur.fetchone()[0]:
                    raise NoRows("The source is a standby, which can be behind the changes that were already copied")
                cur.execute("SELECT c.oid, c.relkind FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace "
                            "WHERE n.nspname = %s AND c.relname = %s AND c.relkind IN ('r', 'p')", (schema, table))
                found = cur.fetchone()
                if found is None:
                    raise NoRows(f"There is no table {schema}.{table} at the source")
                cur.execute(form._PG_COLUMNS, (found[0],))
                described = cur.fetchall()
                columns = [(name, form._pg_type(oid, mod)["type"]) for name, oid, mod, _ in described]
                extensions.register_type(extensions.new_type(tuple({o for _, *some in described for o in (some[0], some[2])}), "AS_TEXT", lambda v, _: v), cur)
                one = sql.SQL("(") + sql.SQL(" AND ").join(sql.SQL("{} = %s").format(sql.Identifier(k)) for k in keys) + sql.SQL(")")
                cur.execute(sql.SQL("SELECT {} FROM {} {} WHERE {}").format(
                    sql.SQL(", ").join(sql.Identifier(c) for c, _ in columns), sql.SQL("" if found[1] == "p" else "ONLY"), sql.Identifier(schema, table),
                    sql.SQL(" OR ").join([one] * len(wanted))), [str(v) for row in wanted for v in row])
                return [{c: form._pg_value(v, kind) for (c, kind), v in zip(columns, row)} for row in cur.fetchall()]
        finally:
            conn.close()


def _mysql(source: Source, schema: str, table: str, keys: List[str], wanted: List[List[Any]]) -> List[Row]:
    from pymysql.converters import conversions

    schema = schema or source.database_name
    with form._login(source) as (host, port, password):
        conn = db_tls.mysql_connect(source.ssl_enabled, source.ssl_config, host=host, port=port, user=source.username, password=password,
                                    connect_timeout=10, read_timeout=SECONDS, charset="utf8mb4",
                                    conv={k: v for k, v in conversions.items() if not isinstance(k, int)})  # values stay text
        try:
            with conn.cursor() as cur:
                cur.execute("SET SESSION time_zone = '+00:00'")
                cur.execute("SET SESSION TRANSACTION READ ONLY")
                cur.execute("SELECT COLUMN_NAME, LOWER(DATA_TYPE), LOWER(COLUMN_TYPE), CHARACTER_SET_NAME, NUMERIC_PRECISION, NUMERIC_SCALE "
                            "FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s ORDER BY ORDINAL_POSITION", (schema, table))
                described = cur.fetchall()
                if not described:
                    raise NoRows(f"There is no table {schema}.{table} at the source, or its login may not read it")
                columns = [(d[0], d[1], form._my_type(*d[1:])["type"]) for d in described]
                decimals = {d[0] for d in described if d[1] in ("decimal", "numeric")}
                one = "(" + " AND ".join(f"{form._tick(k)} = {'CAST(%s AS DECIMAL(65,30))' if k in decimals else '%s'}" for k in keys) + ")"
                names = ", ".join(form._tick(c) for c, _, _ in columns)
                cur.execute(f"SELECT {names} FROM {form._tick(schema)}.{form._tick(table)} WHERE {' OR '.join([one] * len(wanted))}",  # noqa: S608 - the names are quoted
                            [v for row in wanted for v in row])
                return [{c: form._my_value(v, kind, declared) for (c, kind, declared), v in zip(columns, row)} for row in cur.fetchall()]
        finally:
            conn.close()


def _mongodb(source: Source, schema: str, table: str, keys: Sequence[str], wanted: List[List[Any]]) -> List[Row]:
    from bson.codec_options import CodecOptions, DatetimeConversion
    from pymongo import ReadPreference

    ids = [form_ for row in wanted for form_ in _spellings(row[0])]
    with form._login(source) as (host, port, password):
        with form._mongo_client(source, host, port, password) as client:
            found = client.get_database(schema or source.database_name, read_preference=ReadPreference.PRIMARY,
                                        codec_options=CodecOptions(tz_aware=False, datetime_conversion=DatetimeConversion.DATETIME_AUTO))
            documents = list(found[table].find({"_id": {"$in": ids}}).max_time_ms(SECONDS * 1000))
    return [{n: form._bson_value(v) for n, v in d.items()} for d in documents]


def _spellings(key: Any) -> List[Any]:
    """Every ``_id`` that a copy writes as this key."""
    from bson import Decimal128, Int64, ObjectId

    out = [key]
    if ObjectId.is_valid(str(key)):
        out.append(ObjectId(str(key)))
    try:
        number = Decimal(str(key))
        if number == int(number) and abs(number) < 2**63:
            out.append(Int64(int(number)))
        out.append(Decimal128(str(key)))
    except (InvalidOperation, ValueError, OverflowError):
        pass
    return out
