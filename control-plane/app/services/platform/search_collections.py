"""Which tables of vector stores can be searched, and what the search service needs to know about them."""
from __future__ import annotations

from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Tuple
from uuid import UUID

from sqlalchemy.orm import Session, joinedload

from app.connectors import vectors
from app.models.connection import Connection, Stream
from app.models.search import SearchCollection
from app.models.source_destination import Destination
from app.services.platform import connect_settings

Where = Tuple[UUID, str, str]  # destination, schema, table


class Table(NamedTuple):
    schema: str
    table: str
    connections: List[Connection]  # that write it
    helper: bool  # holds rights or people, not documents

    @property
    def live(self) -> bool:
        """Changes arrive, also those of rights."""
        return any(c.status == "active" for c in self.connections)


def is_vector_store(destination: Destination) -> bool:
    return kind_of(destination) in vectors.TYPES and connect_settings.of(destination.connection_config) is not None


def kind_of(destination: Destination) -> str:
    return (destination.connector_definition.connector_type or "").lower()


def _named(name: Any, schema: str, table: str) -> bool:
    """Like ``is`` in platform-go/internal/connect/vectors: with or without the schema."""
    return bool(name) and str(name).lower() in (table.lower(), f"{schema}.{table}".lower())


def _is_helper(settings: Dict[str, Any], schema: str, table: str) -> bool:
    rights = settings.get("rights") or "access"
    if rights == "access":
        return any(_named(settings.get(key) or default, schema, table)
                   for key, default in (("access_table", "access"), ("principals_table", "principals")))
    return rights == "table" and _named(settings.get("rights_table"), schema, table) \
        and not _named(settings.get("rights_documents_table"), schema, table)


def tables_of(db: Session, destinations: Iterable[Destination]) -> Dict[UUID, List[Table]]:
    """The tables that connections write into these destinations. Switched off ones have no connection."""
    by_id = {d.destination_id: d for d in destinations}
    found: Dict[Where, List[Connection]] = {}
    rows = (db.query(Connection, Stream).join(Stream, Stream.connection_id == Connection.connection_id)
            .filter(Connection.destination_id.in_(by_id), Connection.is_deleted.is_(False)))
    for connection, stream in rows:
        dest = by_id[connection.destination_id]
        # The same names that the connect service gets (api/platform/connect.py).
        schema = stream.destination_schema_name or (dest.connection_config or {}).get("namespace") or "dw"
        writers = found.setdefault((dest.destination_id, schema, stream.destination_table_name or stream.source_table_name), [])
        if stream.is_enabled and connection not in writers:
            writers.append(connection)
    out: Dict[UUID, List[Table]] = {i: [] for i in by_id}
    for (dest_id, schema, table), writers in sorted(found.items(), key=lambda f: f[0][1:]):
        settings = connect_settings.of(by_id[dest_id].connection_config) or {}
        out[dest_id].append(Table(schema, table, writers, _is_helper(settings, schema, table)))
    return out


def for_service(destination: Destination, schema: str, table: str, row: Optional[SearchCollection] = None) -> Dict[str, Any]:
    """What the search service opens a table with. It has passwords: only for the service."""
    return {"collection_id": str(row.collection_id) if row else "", "name": row.name if row else f"{schema}.{table}",
            "description": row.description if row else "", "connector_type": kind_of(destination),
            "destination_id": str(destination.destination_id),
            "settings": connect_settings.unseal(connect_settings.of(destination.connection_config)),
            "schema": schema, "table": table, "per_minute": row.per_minute if row else 60,
            "log_questions": bool(row and row.log_questions)}


def destination_of(db: Session, destination_id: UUID) -> Optional[Destination]:
    row = (db.query(Destination).options(joinedload(Destination.connector_definition))
           .filter(Destination.destination_id == destination_id, Destination.is_deleted.is_(False)).first())
    return row if row is not None and is_vector_store(row) else None


def why_not(row: SearchCollection, destination: Optional[Destination], tables: List[Table]) -> Optional[str]:
    """Why nobody can search a collection now, in words for a person. None when they can."""
    if destination is None:
        return "The vector store was removed."
    if not row.enabled:
        return "Switched off."
    table = next((t for t in tables if (t.schema, t.table) == (row.dest_schema, row.dest_table)), None)
    if table is None or not table.connections:
        return "No connection writes this table any more, so changed rights would not be seen."
    if table.helper:
        return "This table holds rights or people, not documents."
    if not table.live:
        return "Its connection is not running, so changed rights would not be seen. Start the connection."
    return None


def served(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """The collections that the search service answers for. Rights must keep arriving: a paused
    connection would leave a person with access that was taken away since."""
    rows = db.query(SearchCollection).filter(
        SearchCollection.enabled.is_(True),
        SearchCollection.bank_id.is_(None) if bank_id is None else SearchCollection.bank_id == bank_id).all()
    destinations = {i: destination_of(db, i) for i in {r.destination_id for r in rows}}
    tables = tables_of(db, [d for d in destinations.values() if d is not None])
    return [for_service(destinations[r.destination_id], r.dest_schema, r.dest_table, r) for r in rows
            if why_not(r, destinations[r.destination_id], tables.get(r.destination_id, [])) is None]
