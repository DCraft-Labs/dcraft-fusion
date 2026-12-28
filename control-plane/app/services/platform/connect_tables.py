"""Tables at a destination: which streams fill them, and what their reloads removed.

A copy is only right if one source table fills it. A reload removes the rows it did not bring,
and emptying the source table empties the copy; both would hit the rows of the others. So a
second one is refused. Where two exist already, their rows are never removed, and people are told.
"""
from __future__ import annotations

from collections import defaultdict
from datetime import datetime, timezone
from typing import Any, Dict, Iterable, List, Optional, Sequence, Set, Tuple
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy import and_, or_, text
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.auth.scope import may_open
from app.models.connect_writers import ConnectReload
from app.models.connection import Connection, Stream
from app.models.source_destination import Destination
from app.models.system import Alert
from app.services.platform import connect_settings, lake_place
from app.services.platform.privacy_models import KnownCopy
from app.services.platform.upkeep_destinations import is_lake

POSTGRES = ("postgres", "postgresql")
KEPT = "connect_rows_kept"
ELSEWHERE = "Another connection"

# The settings that say which system it is. Rather too few than too many: a table that is taken
# for shared by mistake keeps old rows and says so, the other mistake deletes somebody's rows.
_PLACE = {
    "clickhouse": ("host",), "snowflake": ("account", "database"), "bigquery": ("project",),
    "redshift": ("host", "database"), "motherduck": ("region", "database"), "fabric": ("workspace", "lakehouse"),
    "delta": ("storage", "account", "bucket", "folder"), "pgvector": ("host", "port", "database"),
    "qdrant": ("url",), "opensearch": ("url",), "elasticsearch": ("url",), "pinecone": ("index",),
}


def kind_of(dest: Destination) -> str:
    return (dest.connector_definition.connector_type or "").lower() if dest.connector_definition else "postgres"


def place(dest: Destination) -> Optional[Tuple[Any, ...]]:
    """Two destinations with the same place write to the same system. None: not known. Compare lakes with ``_same``."""
    kind, config = kind_of(dest), dest.connection_config or {}
    if is_lake(dest):
        return lake_place.of(dest)
    if kind in POSTGRES:
        values = [config.get("host"), config.get("port") or 5432, config.get("database_name") or config.get("database")]
        kind = "postgres"
    else:
        config = connect_settings.of(config) or {}
        values = [config.get(k) for k in _PLACE.get(kind, ())]
        if kind == "pgvector":  # its tables and those of a PostgreSQL destination can be in one database
            kind, values[1] = "postgres", values[1] or 5432
    if not values:
        return None
    return (kind, *(str(v or "").strip().strip("/").removesuffix(".").lower() for v in values))


def _same(dest: Destination, home: Destination, here: Tuple[Any, ...]) -> bool:
    if is_lake(dest) != is_lake(home):
        return False
    return lake_place.same(place(dest), here) if is_lake(home) else place(dest) == here


def schema_of(stream: Stream, dest: Destination) -> str:
    """As the capture side chooses it."""
    return stream.destination_schema_name or (dest.connection_config or {}).get("namespace") or "dw"


def ref_of(stream: Stream, dest: Destination) -> str:
    return f"{schema_of(stream, dest)}.{stream.destination_table_name or stream.source_table_name}".lower()


def _neighbours(db: Session, home: Destination) -> List[Tuple[Stream, Connection, Destination]]:
    """Every stream that writes to the same system. A connection that is paused or a stream that is
    switched off counts: its rows are still there. A draft has never written any."""
    here = place(home)
    if here is None:
        return []
    there = Connection.is_deleted.is_(False)
    if is_lake(home):  # what a deleted connection copied stays in the lake, and is nothing for another customer
        there = or_(there, and_(Connection.initial_load_started_at.isnot(None), Connection.bank_id.is_distinct_from(home.bank_id)))
    same = [d.destination_id for d in db.query(Destination).join(Connection, Connection.destination_id == Destination.destination_id)
            .filter(there).distinct() if _same(d, home, here)]
    return (db.query(Stream, Connection, Destination).join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Destination.destination_id.in_({*same, home.destination_id}), there).all())


def _others(db: Session, connection: Connection, dest: Destination) -> Dict[UUID, List[Connection]]:
    """For each stream of the connection that shares its table: the connections it shares it with."""
    filled: Dict[str, List[Tuple[Stream, Connection]]] = defaultdict(list)
    for stream, conn, home in _neighbours(db, dest):
        if conn.status != "draft" or conn.connection_id == connection.connection_id:
            filled[ref_of(stream, home)].append((stream, conn))
    out: Dict[UUID, List[Connection]] = {}
    for streams in filled.values():
        for stream, conn in streams:
            # Several tables of one connection may be put together in one lake table on purpose.
            rest = [c for s, c in streams if s is not stream and not (is_lake(dest) and c.connection_id == conn.connection_id)]
            if conn.connection_id == connection.connection_id and rest:
                out[stream.stream_id] = rest
    return out


def _left_by_others(db: Session, dest: Destination) -> Set[str]:
    """Lake tables that other customers filled under a name they do not use any more: their rows are still there."""
    if not is_lake(dest):
        return set()
    here = place(dest)
    rows = db.query(KnownCopy.table_ref, Destination).join(Destination, Destination.destination_id == KnownCopy.destination_id).filter(
        KnownCopy.gone_at.is_(None), KnownCopy.bank_id.is_distinct_from(dest.bank_id)).all()
    return {ref for ref, home in rows if _same(home, dest, here)}


def refuse_shared(db: Session, connection: Connection, user: Any, changed: Optional[Sequence[Stream]] = None) -> None:
    """Call before the commit that adds or changes streams. ``changed``: only these are looked at."""
    dest = db.get(Destination, connection.destination_id)
    if dest is None or (here := place(dest)) is None or connection.status == "draft":
        return
    if is_lake(dest) and changed is None and connection.initial_load_started_at is not None:
        return  # it wrote there before this was refused; stopping it now would lose changes. lake_shared tells people
    _refuse(db, connection, dest, here, user,
            changed if changed is not None else db.query(Stream).filter(Stream.connection_id == connection.connection_id).all())


def whereabouts(dest: Destination) -> Tuple[Any, Any]:
    """What decides which tables the connections of a destination write to, besides their own settings."""
    return place(dest), (dest.connection_config or {}).get("namespace")


def refuse_moved(db: Session, dest: Destination, user: Any, before: Tuple[Any, Any]) -> None:
    """Call before the commit that changes a destination, with its ``whereabouts`` from before. Its connections go on
    writing at the new place, so the tables there must be free as for a new connection."""
    here, namespace = whereabouts(dest)
    if here is None or (here, namespace) == before:
        return
    for connection in db.query(Connection).filter(Connection.destination_id == dest.destination_id, Connection.is_deleted.is_(False),
                                                  Connection.status != "draft").order_by(Connection.connection_id).all():
        streams = db.query(Stream).filter(Stream.connection_id == connection.connection_id).all()
        _refuse(db, connection, dest, here, user, [s for s in streams if here != before[0] or not s.destination_schema_name])


def _refuse(db: Session, connection: Connection, dest: Destination, here: Tuple[Any, ...], user: Any, streams: Iterable[Stream]) -> None:
    db.execute(text("SELECT pg_advisory_xact_lock(hashtextextended(:place, 0))"), {"place": "fill lake" if is_lake(dest) else "fill " + " ".join(here)})
    db.flush()
    others, left = _others(db, connection, dest), _left_by_others(db, dest)
    for stream in streams:
        found = others.get(stream.stream_id, [])
        if not stream.is_enabled or not (found or ref_of(stream, dest) in left):
            continue
        known = next((c for c in found if may_open(c, user)), None)
        if known is None:  # not said why: which tables another customer copies is their business
            raise HTTPException(status.HTTP_409_CONFLICT, detail=(
                f"The table name {ref_of(stream, dest)} cannot be used at this destination. Choose another schema or table name."))
        raise HTTPException(status.HTTP_409_CONFLICT, detail=(
            f"{_name(known, connection, user)} already fills the table {ref_of(stream, dest)} there. Two tables cannot be copied into "
            "one: a reload of the one would remove the rows of the other. Choose another name for this table at the destination."))


def _name(other: Connection, connection: Connection, user: Any) -> str:
    if other.connection_id == connection.connection_id:
        return "Another table of this connection"
    return f"The connection '{other.connection_name}'" if may_open(other, user) else ELSEWHERE


def tables(db: Session, connection: Connection) -> List[Dict[str, Any]]:
    """For the writers, at the end of a reload and before a table is emptied."""
    dest = db.get(Destination, connection.destination_id)
    if dest is None:
        return []
    others, again = _others(db, connection, dest), _to_clear(db, connection, dest)
    return [{"source_schema": s.source_schema_name or "", "source_table": s.source_table_name, "dest_schema": schema_of(s, dest),
             "dest_table": s.destination_table_name or s.source_table_name, "enabled": bool(s.is_enabled), "shared": s.stream_id in others,
             "clear": ref_of(s, dest) in again}
            for s in db.query(Stream).filter(Stream.connection_id == connection.connection_id).order_by(Stream.stream_id)]


def _to_clear(db: Session, connection: Connection, dest: Destination) -> Set[str]:
    """Tables that the older PostgreSQL writer filled and that were not loaded since the move. Their
    first load must remove what the source does not have any more, as a reload does."""
    moved = (dest.connection_config or {}).get("moved_at")
    if not moved or connection.created_at is None or connection.created_at >= datetime.fromisoformat(moved):
        return set()
    done = {ref for (ref,) in db.query(ConnectReload.table_ref).filter(
        ConnectReload.connection_id == connection.connection_id, ConnectReload.ended_at >= datetime.fromisoformat(moved))}
    return {ref_of(s, dest) for s in db.query(Stream).filter(
        Stream.connection_id == connection.connection_id, Stream.created_at < datetime.fromisoformat(moved))} - done


def shared_with(db: Session, connection: Connection, user: Any) -> List[Dict[str, Any]]:
    """For the connection page."""
    dest = db.get(Destination, connection.destination_id)
    if dest is None:
        return []
    others = _others(db, connection, dest)
    if connection.status == "draft":  # nothing is written yet, so there is nothing to say about others
        others = {i: seen for i, found in others.items() if (seen := [c for c in found if may_open(c, user)])}
    streams = {s.stream_id: s for s in db.query(Stream).filter(Stream.stream_id.in_(others))}
    return [{"table_ref": ref_of(streams[i], dest), "with": sorted({_name(c, connection, user) for c in found})} for i, found in others.items()]


def save_reloads(db: Session, connection: Connection, report: Iterable[Dict[str, Any]]) -> None:
    """The writer may send this again after a crash. The caller commits."""
    now = datetime.now(timezone.utc)
    for row in report:
        values = {"removed": row["removed"], "kept_because": row["kept_because"], "ended_at": now}
        db.execute(pg_insert(ConnectReload).values(connection_id=connection.connection_id, table_ref=row["table_ref"].lower(), **values)
                   .on_conflict_do_update(index_elements=["connection_id", "table_ref"], set_=values))
    dest = db.get(Destination, connection.destination_id)
    wanted = {ref_of(s, dest) for s in db.query(Stream).filter(Stream.connection_id == connection.connection_id, Stream.is_enabled.is_(True))}
    kept = [r for r in last_reloads(db, connection.connection_id) if r.kept_because and r.table_ref in wanted]
    message = "; ".join(f"{r.table_ref}: {r.kept_because}" for r in kept[:20])
    alert(db, connection, KEPT, "warning", "Rows that are gone at the source may still be in the copy",
          f"The tables were loaded again, but old rows were not removed. {message}. Load the tables again once the cause is gone." if kept else None)


def last_reloads(db: Session, connection_id: UUID) -> List[ConnectReload]:
    return (db.query(ConnectReload).filter(ConnectReload.connection_id == connection_id)
            .order_by(ConnectReload.ended_at.desc(), ConnectReload.table_ref).populate_existing().all())


def alert(db: Session, connection: Connection, kind: str, severity: str, title: str, message: Optional[str]) -> None:
    """One open alert of a kind for a connection. Without a message, it is over. The caller commits."""
    found = db.query(Alert).filter(Alert.connection_id == connection.connection_id, Alert.alert_type == kind, Alert.resolved.is_(False)).first()
    if message is None:
        if found is not None:
            found.resolved, found.resolved_at = True, datetime.now(timezone.utc)
        return
    if found is None:
        found = Alert(connection_id=connection.connection_id, bank_id=connection.bank_id, sub_tenant_id=connection.sub_tenant_id,
                      alert_type=kind, resolved=False)
        db.add(found)
    found.severity, found.title, found.message = severity, title, message[:4000]
