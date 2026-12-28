"""Which tables a connection sends where, in the shape the policy service judges."""
from __future__ import annotations

from collections import defaultdict
from typing import Any, Dict, List, NamedTuple, Optional, Sequence, Set, Tuple
from uuid import UUID

from sqlalchemy.orm import Session, joinedload

from app.models.connection import Connection, Stream
from app.models.platform import TableRule, TableSchema
from app.models.source_destination import Destination, Source
from app.services.platform import capture_columns, residency_places as places
from app.services.platform.access_tables import mine
from app.services.platform.privacy_tables import steps_of, stream_target

# Sources whose list of columns is complete. For all others it was guessed from a sample.
_KNOWN_COLUMNS = {"postgres", "postgresql", "mysql", "mariadb", "sqlserver", "oracle", "salesforce", "jira", "google_drive", "sharepoint"}
_PARTIAL_MASKS = {"hash", "keyed_hash", "token", "last4", "first4", "email"}

_FILE_TABLES = ("files", "attachments")  # what the document sources call them
Table = Tuple[UUID, str, str]  # source, schema and name there


class Sent(NamedTuple):
    connection: Connection
    stream: Stream
    copy: Dict[str, Any]
    spots: List[places.Spot]


def _table(source_id: UUID, stream: Stream) -> Table:
    return source_id, (stream.source_schema_name or "").lower(), stream.source_table_name.lower()


def _emptied(stream: Stream) -> Set[str]:
    """Columns that a mask empties before they are written, and that no other step reads."""
    steps = steps_of(stream)
    out = set()
    for i, step in enumerate(steps):
        column = str(step.get("column") or "").lower()
        if (step.get("type") == "mask" and column and str(step.get("strategy") or "").lower() in ("null", "redact")
                and str(step.get("output_column") or column).lower() == column):
            others = " ".join(str(s) for j, s in enumerate(steps) if j != i).lower()
            if column not in others:
                out.add(column)
    return out


def _discovered(source: Source) -> Dict[Tuple[str, str], List[str]]:
    kind = (source.connector_definition.connector_type if source.connector_definition else "").lower()
    if kind not in _KNOWN_COLUMNS:
        return {}
    out = {}
    for schema in (source.discovery_cache or {}).get("schemas") or []:
        for t in schema.get("tables") or []:
            names = [c.get("column_name") for c in t.get("columns") or []]
            if names and all(names):
                key = (str(t.get("schema_name") or schema.get("schema_name") or "").lower(), str(t.get("table_name") or "").lower())
                out[key] = [n.lower() for n in names]
    return out


def _embedded(config: Dict[str, Any], table: str, columns: Optional[List[str]]) -> Optional[List[str]]:
    """The columns whose text goes to the embedding server (setting ``text_columns``)."""
    general: Optional[List[str]] = None
    for line in str(config.get("text_columns") or "").splitlines():
        head, colon, rest = line.partition(":")
        names = [n.strip().lower() for n in (rest if colon else head).split(",") if n.strip()]
        if colon and head.strip().lower() == table:
            return names or columns
        if not colon and names:
            general = names
    return general or columns


def build(db: Session, bank_id: Optional[UUID], connections: Sequence[Connection],
          only: Optional[Stream] = None) -> List[Sent]:
    """Every enabled table of these connections, or just one table."""
    if not connections:
        return []
    ids = {c.connection_id for c in connections}
    sources = {s.source_id: s for s in db.query(Source).options(joinedload(Source.connector_definition))
               .filter(Source.source_id.in_({c.source_id for c in connections}))}
    rows = (mine(db.query(Stream, Connection, Destination), Connection, bank_id)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .options(joinedload(Destination.connector_definition))
            .filter(Connection.is_deleted.is_(False), Stream.is_enabled.is_(True)).all())
    copies_of: Dict[Table, Set[str]] = defaultdict(set)
    written: Dict[str, Set[Tuple[Table, UUID]]] = defaultdict(set)
    for stream, conn, dest in rows:
        table, ref = _table(conn.source_id, stream), stream_target(stream, dest)
        copies_of[table].add(ref)
        written[ref].add((table, dest.destination_id))

    seen: Dict[Tuple[UUID, str, str], List[str]] = {}
    for s in db.query(TableSchema).filter(TableSchema.connection_id.in_(ids)).order_by(TableSchema.schema_id):
        seen[s.connection_id, s.source_schema.lower(), s.source_table.lower()] = [
            str(c.get("name")).lower() for c in s.columns or [] if c.get("name")]
    found = {source_id: _discovered(s) for source_id, s in sources.items()}
    choices = capture_columns.applied(db, [stream.stream_id for stream, _, _ in rows])
    known = places.saved(db, bank_id)
    typed = {r.table_ref: r.region for r in mine(db.query(TableRule), TableRule, bank_id) if r.region}

    out: List[Sent] = []
    for stream, conn, dest in rows:
        if conn.connection_id not in ids or (only is not None and stream.stream_id != only.stream_id):
            continue
        table, own = _table(conn.source_id, stream), stream_target(stream, dest)
        # Another table with the same name in another destination may have its own tags.
        refs = [ref for ref in sorted(copies_of[table], key=lambda r: (r != own, r))
                if not any(t != table and d != dest.destination_id for t, d in written[ref])]
        names = [own, f"{table[1] or 'public'}.{table[2]}"]
        columns = seen.get((conn.connection_id, table[1], table[2])) or found.get(conn.source_id, {}).get(table[1:])
        if (sources[conn.source_id].connector_definition.connector_type or "").lower() not in _KNOWN_COLUMNS:
            columns = None
        columns = capture_columns.names_sent(choices.get(stream.stream_id), columns)
        if columns is not None:
            emptied = _emptied(stream)
            columns = [c for c in columns if c not in emptied]

        spot = places.spot_of(dest)
        regions = places.regions(known.get(spot.place)) or [r for r in [typed.get(own)] if r]
        base = {"refs": refs, "names": names}
        out.append(Sent(conn, stream, {**base, "columns": columns,
                                       "places": [{"name": spot.label, "regions": regions}]}, [spot]))
        for embedding in places.embeddings_of(dest):
            out.append(Sent(conn, stream, {
                **base, "columns": _embedded(spot.config, stream.destination_table_name.lower(), columns),
                "places": [{"name": embedding.label, "regions": places.regions(known.get(embedding.place))}]}, [embedding]))
        if table[2] in _FILE_TABLES and (columns is None or "text" in columns):  # their pictures and recordings, which become its text
            for service in places.services_of(sources[conn.source_id]):
                out.append(Sent(conn, stream, {
                    **base, "columns": None if columns is None else ["text"],
                    "places": [{"name": service.label, "regions": places.regions(known.get(service.place))}]}, [service]))
    return out
