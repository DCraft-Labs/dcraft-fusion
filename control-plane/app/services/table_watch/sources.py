"""Asks a source for the newest value of a time column. One indexed look-up per table, read only, with a time limit."""
from __future__ import annotations

import logging
import re
from contextlib import contextmanager
from datetime import date, datetime, time, timezone
from typing import Any, Callable, Iterator, List, NamedTuple, Optional

from app.models.source_destination import Source
from app.services.platform import sample_rows
from app.services.table_watch.judge import TimeColumn, choose
from app.utils import db_tls
from app.utils.db_tester import pg_address

log = logging.getLogger(__name__)

SECONDS = 5
SMALL_BYTES = 50_000_000
MONGO_ID = "_id"  # an ObjectId begins with the second in which it was made


class CannotRead(Exception):
    """Why, for the person who looks at the table."""


def in_our_words(exc: BaseException) -> Optional[str]:
    """Why, when we wrote the text ourselves. A driver's text can hold the login."""
    from app.services.platform.upkeep_catalogs import Unsupported
    from app.utils.iceberg_tester import causes
    from app.utils.public_http import BlockedAddress

    return next((str(e) for e in causes(exc) if isinstance(e, (CannotRead, BlockedAddress, Unsupported))), None)


class Newest(NamedTuple):
    column: str
    value: Optional[datetime]  # None: the table is empty


Ask = Callable[[str, str, Optional[str]], Newest]


def as_time(value: Any) -> Optional[datetime]:
    """Times without a zone are kept as if they were UTC, on both sides, so that they can be compared."""
    if value is None or isinstance(value, str) and not value.strip():
        return None
    if isinstance(value, str):
        text = re.sub(r"(\.\d{6})\d+", r"\1", value.strip()).replace("Z", "+00:00").replace("+00:00+00:00", "+00:00")
        value = datetime.fromisoformat(text)
    if isinstance(value, date) and not isinstance(value, datetime):
        value = datetime.combine(value, time())
    return value.replace(tzinfo=timezone.utc) if value.tzinfo is None else value.astimezone(timezone.utc)


@contextmanager
def open_source(source: Source) -> Iterator[Ask]:
    """A function that asks for one table: ``(schema, table, chosen column or None, copied columns or None for all)``."""
    kind = (source.connector_definition.connector_type or "").lower()
    opener = {"postgres": _postgres, "postgresql": _postgres, "mysql": _mysql, "mariadb": _mysql, "mongodb": _mongodb}.get(kind)
    if opener is None:
        raise CannotRead("How fresh the copy is can be checked for PostgreSQL, MySQL, MariaDB and MongoDB sources only.")
    with opener(source) as ask:
        yield ask


def _left_out(column: str, copied: Optional[List[str]]) -> None:
    if copied is not None and column not in copied:
        raise CannotRead(f"The chosen column {column} is left out of the copy. Choose another one for this table.")


def _picked(columns: List[TimeColumn], small: bool, chosen: Optional[str], copied: Optional[List[str]] = None) -> str:
    if chosen:
        if chosen not in {c.name for c in columns}:
            raise CannotRead(f"The chosen column {chosen} is not a date or time column of this table.")
        _left_out(chosen, copied)
        return chosen
    if copied is not None:  # the copy can only be asked about columns it has
        columns = [c for c in columns if c.name in copied]
    name, why_not = choose(columns, small)
    if name is None:
        raise CannotRead(why_not or "")
    return name


_PG_TABLE = "SELECT c.oid, pg_catalog.pg_table_size(c.oid), c.relkind FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = %s AND c.relname = %s AND c.relkind IN ('r', 'p')"
_PG_TIMES = """SELECT a.attname, EXISTS (SELECT 1 FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class x ON x.oid = i.indexrelid
    JOIN pg_catalog.pg_am m ON m.oid = x.relam WHERE i.indrelid = a.attrelid AND i.indkey[0] = a.attnum AND i.indisvalid AND i.indpred IS NULL AND m.amname = 'btree')
  FROM pg_catalog.pg_attribute a WHERE a.attrelid = %s AND a.attnum > 0 AND NOT a.attisdropped AND a.atttypid IN (1082, 1114, 1184)"""


@contextmanager
def _postgres(source: Source) -> Iterator[Ask]:
    import psycopg2
    from psycopg2 import errors, sql

    with sample_rows._login(source) as (host, port, password), db_tls.postgres(source.ssl_enabled, source.ssl_config) as tls:
        conn = psycopg2.connect(**pg_address(source.host, host, port), dbname=source.database_name, user=source.username, password=password,
                                connect_timeout=10, application_name="dcraft-table-watch", **tls)
        conn.set_session(readonly=True, autocommit=True)
        try:
            with conn.cursor() as cur:
                cur.execute(f"SET statement_timeout = '{SECONDS}s'; SET lock_timeout = '1s'; SET TimeZone = 'UTC'")

                def ask(schema: str, table: str, chosen: Optional[str], copied: Optional[List[str]] = None) -> Newest:
                    cur.execute(_PG_TABLE, (schema or "public", table))
                    found = cur.fetchone()
                    if found is None:
                        raise CannotRead("The table is not at the source any more.")
                    cur.execute(_PG_TIMES, (found[0],))
                    # A partitioned table shows no size of its own, so it counts as large.
                    column = _picked([TimeColumn(*row) for row in cur.fetchall()], found[2] == "r" and found[1] < SMALL_BYTES, chosen, copied)
                    name = sql.Identifier(column)
                    try:  # infinity is a value of PostgreSQL that no other system knows
                        cur.execute(sql.SQL("SELECT max({0})::text FROM {1} WHERE {0} < 'infinity'").format(name, sql.Identifier(schema or "public", table)))
                    except errors.QueryCanceled as exc:
                        raise CannotRead(f"The newest value of {column} was not found within {SECONDS} seconds. Add an index on it.") from exc
                    except errors.InsufficientPrivilege as exc:
                        raise CannotRead("The login of the source may not read this table.") from exc
                    value = cur.fetchone()[0]
                    return Newest(column, as_time(f"{value}:00" if value and re.search(r"[+-]\d\d$", value) and ":" in value else value))

                yield ask
        finally:
            conn.close()


@contextmanager
def _mysql(source: Source) -> Iterator[Ask]:
    import pymysql
    from pymysql.converters import conversions

    with sample_rows._login(source) as (host, port, password):
        conn = db_tls.mysql_connect(source.ssl_enabled, source.ssl_config, host=host, port=port, user=source.username, password=password,
                                    connect_timeout=10, read_timeout=SECONDS + 5,
                               charset="utf8mb4", autocommit=True, conv={k: v for k, v in conversions.items() if not isinstance(k, int)})
        try:
            with conn.cursor() as cur:
                cur.execute("SET SESSION time_zone = '+00:00'")
                cur.execute("SET SESSION TRANSACTION READ ONLY")
                for limit in (f"max_execution_time = {SECONDS * 1000}", f"max_statement_time = {SECONDS}"):  # MySQL, MariaDB
                    try:
                        cur.execute(f"SET SESSION {limit}")
                    except pymysql.MySQLError:
                        pass

                def ask(schema: str, table: str, chosen: Optional[str], copied: Optional[List[str]] = None) -> Newest:
                    where = (schema or source.database_name, table)
                    cur.execute("SELECT DATA_LENGTH FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s", where)
                    found = cur.fetchone()
                    if found is None:
                        raise CannotRead("The table is not at the source any more, or its login may not read it.")
                    cur.execute("SELECT c.COLUMN_NAME, EXISTS (SELECT 1 FROM INFORMATION_SCHEMA.STATISTICS s WHERE s.TABLE_SCHEMA = c.TABLE_SCHEMA "
                                "AND s.TABLE_NAME = c.TABLE_NAME AND s.COLUMN_NAME = c.COLUMN_NAME AND s.SEQ_IN_INDEX = 1) FROM INFORMATION_SCHEMA.COLUMNS c "
                                "WHERE c.TABLE_SCHEMA = %s AND c.TABLE_NAME = %s AND LOWER(c.DATA_TYPE) IN ('datetime', 'timestamp', 'date')", where)
                    times = [TimeColumn(name, str(indexed) == "1") for name, indexed in cur.fetchall()]
                    column = _picked(times, int(found[0] or 0) < SMALL_BYTES, chosen, copied)
                    tick = sample_rows._tick
                    try:
                        cur.execute(f"SELECT MAX({tick(column)}) FROM {tick(where[0])}.{tick(table)}")  # noqa: S608 - the names are quoted
                        value = cur.fetchone()[0]
                    except pymysql.MySQLError as exc:
                        if exc.args and exc.args[0] in (3024, 1969):
                            raise CannotRead(f"The newest value of {column} was not found within {SECONDS} seconds. Add an index on it.") from exc
                        raise
                    return Newest(column, None if value and str(value).startswith("0000") else as_time(value))

                yield ask
        finally:
            conn.close()


@contextmanager
def _mongodb(source: Source) -> Iterator[Ask]:
    from bson import ObjectId
    from pymongo import DESCENDING
    from pymongo.errors import ExecutionTimeout

    with sample_rows._login(source) as (host, port, password):
        with sample_rows._mongo_client(source, host, port, password) as client:
            def ask(schema: str, table: str, chosen: Optional[str], copied: Optional[List[str]] = None) -> Newest:
                collection = client[schema or source.database_name][table]
                column = chosen or MONGO_ID
                if column != MONGO_ID:
                    _left_out(column, copied)
                try:
                    found = next(iter(collection.find({}, {column: 1}).sort(column, DESCENDING).limit(1).max_time_ms(SECONDS * 1000)), None)
                except ExecutionTimeout as exc:
                    raise CannotRead(f"The newest value of {column} was not found within {SECONDS} seconds. Add an index on it.") from exc
                if found is None:
                    return Newest(column, None)
                value = found.get(column)
                if column == MONGO_ID:
                    if not isinstance(value, ObjectId):
                        raise CannotRead("The _id of this collection does not hold the time of a document. Choose a date field.")
                    return Newest(column, value.generation_time)
                if not isinstance(value, datetime):
                    raise CannotRead(f"The field {column} does not hold dates.")
                return Newest(column, as_time(value))

            yield ask
