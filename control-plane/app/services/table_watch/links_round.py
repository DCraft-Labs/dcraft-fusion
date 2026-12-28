"""Looks for the links of a table once a day, and every hour for the rows of it that point at nothing."""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import Any, Callable, Dict, List, Optional

from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.table_watch import TableCheck, TableLink
from app.services.platform import connect_tables
from app.services.platform.lineage_graph import newest_schemas
from app.services.table_watch import copies, links, links_read, sources, values, values_round

log = logging.getLogger(__name__)

FIND_EVERY = timedelta(days=1)
EVERY = timedelta(hours=1)
SHOWN_VALUES = 3
STATES = ("proposed", "checked", "refused")


def _name(stream: Stream) -> str:
    return f"{stream.source_schema_name or ''}.{stream.source_table_name}".lstrip(".")


def _columns(db: Session, conn: Connection, streams: Dict[str, Stream]) -> Dict[str, links.Table]:
    schemas = {f"{s or ''}.{t}".lstrip("."): row for (_, s, t), row in newest_schemas(db, [conn.connection_id]).items()}
    return {name: links.Table(name, list(s.primary_keys or (schemas[name].primary_keys if name in schemas else []) or [])) for name, s in streams.items()}


def add(db: Session, conn: Connection, link: links.Link, origin: str, state: str) -> Optional[TableLink]:
    """Keeps a link that is new. One that is there already, refused ones too, stays as a person left it."""
    for row in db.query(TableLink).filter_by(connection_id=conn.connection_id, child_table=link.child, parent_table=link.parent):
        if row.child_columns == link.child_columns and row.parent_columns == link.parent_columns:
            if origin == "source" and row.origin == "name":
                row.origin, row.state = "source", "checked" if row.state == "proposed" else row.state
            return None
    row = TableLink(connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id, child_table=link.child,
                    child_columns=link.child_columns, parent_table=link.parent, parent_columns=link.parent_columns, origin=origin, state=state,
                    waiting={}, examples=[])
    db.add(row)
    db.flush()
    return row


def find(db: Session, conn: Connection, stream: Stream, streams: Dict[str, Stream], now: datetime, check: TableCheck) -> None:
    if check.links_at and now - check.links_at < FIND_EVERY:
        return
    check.links_at = now
    tables = _columns(db, conn, streams)
    name = _name(stream)
    declared: List[links.Link] = []
    try:
        declared = links_read.foreign_keys(conn.source, stream.source_schema_name or "", stream.source_table_name)
    except Exception as exc:  # the driver's text can hold the login
        log.warning("the foreign keys of %s could not be read: %s", name, type(exc).__name__)
    for link in declared:
        parent = next((n for n in streams if n.lower() == link.parent.lower()), None)
        if parent:  # a table that is not copied cannot be compared
            add(db, conn, link._replace(child=name, parent=parent), "source", "checked")
    schema = newest_schemas(db, [conn.connection_id]).get((conn.connection_id, stream.source_schema_name or "", stream.source_table_name))
    taken = {c for link in declared for c in link.child_columns}
    for link in links.guess(tables[name], [c["name"] for c in (schema.columns if schema else []) if c["name"] not in taken], list(tables.values())):
        add(db, conn, link, "name", "proposed")


def _copy_names(stream: Stream, columns: List[str]) -> List[str]:
    names = stream.column_mapping or {}
    if stream.selected_columns is not None and (out := [c for c in columns if c not in stream.selected_columns]):
        raise copies.CannotRead(f"The column {out[0]} is left out of the copy.")
    return [names[c] if isinstance(names.get(c), str) else c for c in columns]


def one(db: Session, conn: Connection, link: TableLink, streams: Dict[str, Stream], copy: Callable[[], copies.Copy], now: datetime) -> None:
    """Checks one link. The caller commits."""
    link.checked_at = now
    child, parent = streams.get(link.child_table), streams.get(link.parent_table)
    if child is None or parent is None:
        link.problem = "One of the two tables is not copied any more."
        return
    ref = connect_tables.ref_of(child, conn.destination)
    try:
        columns = _copy_names(child, link.child_columns)
        looked, found = links_read.missing(copy(), ref, columns, connect_tables.ref_of(parent, conn.destination),
                                           _copy_names(parent, link.parent_columns))
    except Exception as exc:
        if said := sources.in_our_words(exc):
            link.problem = said
        else:
            log.warning("a link of %s could not be checked: %s", link.child_table, type(exc).__name__)
            link.problem = f"The two tables could not be compared ({type(exc).__name__}). We try again in an hour."
        return
    cut = len(found) > links.MOST_WAITING
    settled = links.settle(link.waiting or {}, dict(list(found.items())[:links.MOST_WAITING]), links.wait_of(link.wait_minutes), now)
    personal = values_round.personal_columns(db, conn.bank_id, ref)
    shown = [{"column": c, "kind": values.EMPTY, "examples": [str(v[i]) for v in settled.values[:SHOWN_VALUES]], "rule": None, "hidden": False}
             for i, c in enumerate(columns)]
    values.hide(shown, personal)  # one hidden column hides the whole value
    link.examples = [] if any(s["hidden"] for s in shown) else [" / ".join(str(x) for x in v) for v in settled.values[:SHOWN_VALUES]]
    link.waiting, link.orphan_rows, link.rows_looked_at = settled.waiting, settled.rows, looked
    link.problem = "More than 10,000 values point at nothing, so there are at least this many rows." if cut else None


def due(link: TableLink, now: datetime) -> bool:
    if link.state == "refused":
        return False
    if link.checked_at is None or now - link.checked_at >= EVERY:
        return True
    # Something is missing and not counted yet: look again when its time is over, not only in an hour.
    fresh = len(link.waiting or {}) > 0 and not link.orphan_rows
    return fresh and now - link.checked_at >= max(links.wait_of(link.wait_minutes), timedelta(minutes=5))


def look(db: Session, conn: Connection, check: TableCheck, stream: Stream, streams: Dict[str, Stream], wanted: bool,
         copy: Callable[[], copies.Copy], now: Optional[datetime] = None) -> None:
    if not wanted:
        check.links_at = None
        for link in db.query(TableLink).filter_by(connection_id=conn.connection_id, child_table=_name(stream)):
            link.orphan_rows = link.checked_at = link.problem = None  # what was found while looking says nothing later
            link.waiting, link.examples = {}, []
        return
    now = now or datetime.now(timezone.utc)
    find(db, conn, stream, streams, now, check)
    for link in db.query(TableLink).filter_by(connection_id=conn.connection_id, child_table=_name(stream)):
        if due(link, now):
            one(db, conn, link, streams, copy, now)


def broken(db: Session, connection_id: Any, child: Optional[str] = None) -> List[TableLink]:
    """Links that a person or the source says are true, and that rows break."""
    query = db.query(TableLink).filter(TableLink.connection_id == connection_id, TableLink.state == "checked", TableLink.orphan_rows > 0)
    if child is not None:
        query = query.filter(TableLink.child_table == child)
    return query.order_by(TableLink.child_table, TableLink.parent_table).all()


def words(link: TableLink) -> str:
    return (f"{link.child_table}.{', '.join(link.child_columns)}: {link.orphan_rows:,} rows point at no row of {link.parent_table}")
