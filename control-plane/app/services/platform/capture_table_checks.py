"""Finds tables that a capture worker would refuse, before a person starts to copy them.

One such table stops the whole source, with all its connections. The rule is that of
``check_tables`` in cdc-worker-rust/src/postgres/setup.rs. Other kinds of sources have none.
"""
from __future__ import annotations

import logging
from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Sequence, Tuple

from fastapi import HTTPException, status
from sqlalchemy.orm import Session

from app.config import settings
from app.models.connection import Connection, Stream
from app.models.source_destination import Source
from app.services.platform import capture_modes, capture_server, capture_slots
from app.services.platform.capture_loads import kind_of

log = logging.getLogger(__name__)

MOST_LINES = 50
WHY = "PostgreSQL leaves values out of the log of updates and deletes for these tables, so their changes cannot be copied completely"
HOW = "The owner of the tables runs this once. It makes the log larger, and it does not change any row:"


class Problem(NamedTuple):
    table: str
    problem: str
    sql: List[str]  # what the owner of the table runs; empty: nothing helps


_TABLES = """
SELECT n.nspname, c.relname, c.relkind::text, c.relpersistence::text,
  (SELECT coalesce(array_agg(format('ALTER TABLE %%I.%%I REPLICA IDENTITY FULL;', ln.nspname, l.relname) ORDER BY ln.nspname, l.relname), '{}')
   FROM (SELECT c.oid AS id UNION SELECT p.relid::oid FROM pg_catalog.pg_partition_tree(c.oid) p) part
   JOIN pg_catalog.pg_class l ON l.oid = part.id JOIN pg_catalog.pg_namespace ln ON ln.oid = l.relnamespace WHERE l.relreplident <> 'f')
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
"""
_THESE = "WHERE (n.nspname, c.relname) IN (SELECT * FROM unnest(%s::text[], %s::text[])) ORDER BY 1, 2"
_ALL = ("WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.relpersistence = 'p' AND n.nspname <> 'information_schema' "
        "AND n.nspname !~ '^pg_' ORDER BY 1, 2")


def applies(source: Source) -> bool:
    return capture_slots.is_postgres(source) and settings.capture_loads_type(kind_of(source))


def look(source: Source, tables: Optional[Sequence[Tuple[str, str]]] = None) -> List[Problem]:
    """The tables that cannot be followed as they are; without ``tables`` of the whole database. Raises when the source cannot be asked."""
    with capture_server.connect(source) as conn, conn.cursor() as cur:
        if tables is None:
            cur.execute(_TABLES.replace("%%", "%") + _ALL)
        else:
            cur.execute(_TABLES + _THESE, ([s for s, _ in tables], [t for _, t in tables]))
        rows = cur.fetchall()
    found = [p for p in (_judge(*row) for row in rows) if p is not None]
    there = {(row[0], row[1]) for row in rows}
    return found + [Problem(f"{s}.{t}", "does not exist at the source", []) for s, t in tables or () if (s, t) not in there]


def _judge(schema: str, table: str, kind: str, persistence: str, lines: List[str]) -> Optional[Problem]:
    name = f"{schema}.{table}"
    if kind not in ("r", "p") or persistence != "p":
        return Problem(name, "is a view, or a foreign or unlogged table. Its changes are not in the log", [])
    return Problem(name, "needs REPLICA IDENTITY FULL", list(lines)) if lines else None


def lines_of(problems: Iterable[Problem]) -> str:
    lines = [line for p in problems for line in p.sql]
    more = len(lines) - MOST_LINES
    return "\n".join(lines[:MOST_LINES] + ([f"-- and {more} more"] if more > 0 else []))


def in_words(problems: List[Problem], with_sql: bool = True) -> str:
    other = "; ".join(f"{p.table} {p.problem}" for p in problems if not p.sql)
    identity = [p for p in problems if p.sql]
    parts = [f"These tables cannot be copied: {other}."] if other else []
    if identity:
        names = ", ".join(p.table for p in identity[:MOST_LINES])
        parts.append(f"{WHY}: {names}. {HOW}" + (f"\n{lines_of(identity)}" if with_sql else ""))
    return "\n".join(parts)


def after_test(source: Source) -> Dict[str, str]:
    """For the test of a source: tables of the whole database that would stop it once a connection copies them."""
    if not applies(source):
        return {}
    try:
        problems = [p for p in look(source) if p.sql]
    except Exception as exc:
        log.warning("source %s: its tables could not be checked: %s", source.source_id, type(exc).__name__)
        return {"warning": "It could not be checked whether its tables can be copied."}
    if not problems:
        return {}
    count = "1 table is" if len(problems) == 1 else f"{len(problems)} tables are"
    return {"warning": f"{count} not ready to be copied. Before you add one of them to a connection, its owner runs its line once. "
                       "It makes the log of the source larger, and it does not change any row.", "warning_sql": lines_of(problems)}


def require(db: Session, connection: Connection, only: Optional[Stream] = None) -> None:
    """Refuse to start with a table that stops the source. A source that cannot be reached is not a reason: its worker tells that."""
    source = db.get(Source, connection.source_id)
    if source is None or not applies(source):
        return
    if capture_modes.mode_of(db, connection) == capture_modes.ONCE and not capture_slots.is_wanted(db, source):
        return  # nobody follows this source, so its log is not read
    with db.no_autoflush:
        streams: List[Any] = [only] if only is not None else db.query(Stream).filter(Stream.connection_id == connection.connection_id).all()
    tables = sorted({(s.source_schema_name or "", s.source_table_name or s.stream_name) for s in streams if s.is_enabled is not False})
    if not tables:
        return
    try:
        problems = look(source, tables)
    except Exception as exc:  # the text of the driver can hold the login
        log.warning("source %s: its tables could not be checked: %s", source.source_id, type(exc).__name__)
        return
    if problems:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=in_words(problems))
