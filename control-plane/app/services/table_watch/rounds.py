"""Looks at the tables that are due and keeps what was found in ``table_checks``. The alert rules
``tables_behind``, ``tables_lost_rows`` and ``tables_emptier`` read it from there."""
from __future__ import annotations

import asyncio
import logging
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Set
from uuid import UUID

from sqlalchemy.orm import Session, joinedload

from app.config import settings
from app.models.capture_choices import CaptureColumns
from app.models.connection import Connection, Stream
from app.models.monitoring import InitialLoadCheckpoint
from app.models.source_destination import Destination, Source
from app.models.table_watch import TableCheck, TableLimit
from app.services.platform import connect_tables
from app.services.table_watch import copies, judge, links_round, sources, values_round
from app.utils.single_run import only_one

log = logging.getLogger(__name__)

STARTUP_DELAY_S, TICK_S = 90, 60
EVERY = timedelta(minutes=5)
CONTENT_EVERY = timedelta(hours=1)
ROUND_S = 240  # what is not reached in this time is first in the next round
PARALLEL = 4
SHARES_EVERY = timedelta(hours=20)  # a database gives one share for the whole table, which changes slowly
STALE = timedelta(hours=1)  # older results say nothing about now
LOADED = ("completed", "done", "failed", "error")


class Limits(NamedTuple):
    is_watched: bool = True
    time_column: Optional[str] = None
    behind_minutes: int = judge.BEHIND_MINUTES
    drop_percent: int = judge.DROP_PERCENT
    empty_points: int = judge.EMPTY_POINTS
    check_values: bool = False  # reads rows of the copy, so a person switches it on
    check_links: bool = False  # reads two whole columns, the same


FIELDS = ("is_watched", "behind_minutes", "drop_percent", "empty_points", "check_values", "check_links")


def merge(*rows: Optional[TableLimit]) -> Limits:
    """From the general to the particular. A time column is only ever set for one table."""
    out = Limits()
    for row in rows:
        if row is not None:
            out = out._replace(**{f: getattr(row, f) for f in FIELDS if getattr(row, f) is not None})
    return out._replace(time_column=rows[-1].time_column if rows and rows[-1] is not None else None)


def limits_of(db: Session, connection_id: UUID) -> Dict[str, TableLimit]:
    return {r.source_table: r for r in db.query(TableLimit).filter(TableLimit.connection_id == connection_id)}


def name_of(stream: Stream) -> str:
    return f"{stream.source_schema_name or ''}.{stream.source_table_name}".lstrip(".")


def is_loading(db: Session, conn: Connection) -> bool:
    """While tables are loaded, rows are missing on purpose."""
    return not conn.initial_load_completed or db.query(InitialLoadCheckpoint.checkpoint_id).filter(
        InitialLoadCheckpoint.connection_id == conn.connection_id, InitialLoadCheckpoint.status.notin_(LOADED)).first() is not None


def _plain(exc: Exception, what: str) -> str:
    if said := sources.in_our_words(exc):
        return said
    log.warning("%s could not be read: %s", what, type(exc).__name__)  # a driver's text can hold the login
    return f"{what} could not be read ({type(exc).__name__}). We try again in a few minutes."


class _Once:
    """Opens a source or a copy when it is first needed, and only once."""

    def __init__(self, stack: ExitStack, opener: Any, what: str):
        self.stack, self.opener, self.what = stack, opener, what
        self.got, self.problem = None, None

    def __call__(self) -> Any:
        if self.problem is not None:
            raise sources.CannotRead(self.problem)
        if self.got is None:
            try:
                self.got = self.stack.enter_context(self.opener())
            except Exception as exc:
                self.problem = _plain(exc, self.what)
                raise sources.CannotRead(self.problem) from exc
        return self.got


def _fresh(check: TableCheck, stream: Stream, limits: Limits, source: _Once, copy: _Once, now: datetime) -> None:
    try:
        asked = source()(stream.source_schema_name or "", stream.source_table_name, limits.time_column, stream.selected_columns)
        if asked.column != check.time_column:
            check.awaited = check.behind_since = check.copy_newest = None
        check.time_column, check.source_newest = asked.column, asked.value
        if judge.needs_copy(asked.value, check.copy_newest, check.awaited):
            wanted = check.awaited or asked.value
            name = (stream.column_mapping or {}).get(asked.column) or asked.column
            check.copy_newest = copy().newest(check.copy_table, name if isinstance(name, str) else asked.column, wanted)
        found = judge.freshness(asked.value, check.copy_newest, check.awaited, check.behind_since, now)
        check.awaited, check.behind_since, check.fresh_problem = found
        check.fresh_at = now
    except Exception as exc:
        check.fresh_problem = _plain(exc, "The table")


def _content(check: TableCheck, limits: Limits, copy: _Once, now: datetime, in_lake: bool, emptied: Set[str]) -> None:
    check.content_at = now
    try:
        found = copy().content(check.copy_table, (check.empty_shares or {}).get("mark"))
    except Exception as exc:
        check.content_problem = _plain(exc, "The copy")
        return
    check.content_problem, check.row_count = None, found.rows
    # A column that was left out or renamed later is empty on purpose.
    sample = found.sample._replace(empty={name: share for name, share in found.sample.empty.items() if name.lower() not in emptied})
    check.row_counts, check.rows_before = judge.count_rows(check.row_counts or [], found.rows, now)
    check.empty_shares, check.emptier = judge.emptier(check.empty_shares or {}, {c: v for c, v in (check.emptier or {}).items() if c.lower() not in emptied},
                                                      sample, limits.empty_points,
                                                      now, timedelta(0) if in_lake else SHARES_EVERY)


def look(db: Session, conn: Connection, until: float) -> int:
    """Check the due tables of one connection. Commits after each."""
    now = datetime.now(timezone.utc)
    known = {c.source_table: c for c in db.query(TableCheck).filter(TableCheck.connection_id == conn.connection_id)}
    set_by = limits_of(db, conn.connection_id)
    streams = {name_of(s): s for s in db.query(Stream).filter(Stream.connection_id == conn.connection_id, Stream.is_enabled.is_(True))}
    for name, check in known.items():
        if name not in streams or not merge(set_by.get(""), set_by.get(name)).is_watched:
            db.delete(check)
    db.commit()
    due = [(known[n].updated_at if n in known else datetime.min.replace(tzinfo=timezone.utc), n) for n in streams
           if n not in known or now - known[n].updated_at >= EVERY]
    looked = 0
    with ExitStack() as stack:
        source = _Once(stack, lambda: sources.open_source(conn.source), "The source")
        copy = _Once(stack, lambda: copies.open_copy(conn.destination), "The destination")
        for _, name in sorted(due):
            limits = merge(set_by.get(""), set_by.get(name))
            if not limits.is_watched:
                continue
            if time.monotonic() > until:
                break
            stream, now = streams[name], datetime.now(timezone.utc)
            ref = connect_tables.ref_of(stream, conn.destination)
            check = known.get(name)
            if check is None or check.copy_table != ref:
                if check is not None:
                    db.delete(check)
                    db.flush()
                check = TableCheck(connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id,
                                   source_table=name, copy_table=ref, row_counts=[], empty_shares={}, emptier={})
                db.add(check)
            _fresh(check, stream, limits, source, copy, now)
            if check.content_at is None or now - check.content_at >= CONTENT_EVERY:
                choice = db.get(CaptureColumns, stream.stream_id)
                emptied = {str(c["name"]).lower() for c in (choice.emptied if choice else [])}
                _content(check, limits, copy, now, copies.is_lake(conn.destination), emptied)
            values_round.look(db, check, limits.check_values, copy, now)
            links_round.look(db, conn, check, stream, streams, limits.check_links, copy, now)
            check.updated_at = now
            db.commit()
            looked += 1
    return looked


def _load(db: Session, connection_id: UUID) -> Optional[Connection]:
    return (db.query(Connection).options(joinedload(Connection.source).joinedload(Source.connector_definition),
                                         joinedload(Connection.destination).joinedload(Destination.connector_definition))
            .filter(Connection.connection_id == connection_id, Connection.is_deleted.is_(False), Connection.status == "active").first())


def _one(connection_id: UUID, until: float) -> None:
    from app.database import SessionLocal

    with SessionLocal() as db:
        try:
            conn = _load(db, connection_id)
            if conn is not None and conn.source is not None and conn.destination is not None and not is_loading(db, conn):
                look(db, conn, until)
        except Exception:
            db.rollback()
            log.exception("the tables of connection %s could not be checked", connection_id)


def run_once() -> None:
    from app.database import SessionLocal

    if not settings.TABLE_CHECKS:
        return
    with only_one("fusion:table-watch") as mine:
        if not mine:
            return
        with SessionLocal() as db:
            ids = [i for (i,) in db.query(Connection.connection_id).filter(Connection.is_deleted.is_(False), Connection.status == "active")]
            db.query(TableCheck).filter(TableCheck.connection_id.notin_(ids)).delete(synchronize_session=False)
            db.commit()
        until = time.monotonic() + ROUND_S
        with ThreadPoolExecutor(PARALLEL, thread_name_prefix="table-watch") as pool:
            list(pool.map(lambda i: _one(i, until), ids))


def recent(checks: Iterable[TableCheck], now: datetime) -> List[TableCheck]:
    return [c for c in checks if now - c.updated_at <= STALE]


async def run() -> None:
    await asyncio.sleep(STARTUP_DELAY_S)
    while True:
        try:
            await asyncio.get_running_loop().run_in_executor(None, run_once)
        except Exception:
            log.exception("the round over the tables failed")
        await asyncio.sleep(TICK_S)
