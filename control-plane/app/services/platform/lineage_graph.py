"""Describes one copied table: every column at the destination, and the source columns it is made from.

Everything comes from the settings: the columns the source sent, the names chosen for them, the
transform steps, and the text columns of a vector store. No row is read.
"""
from __future__ import annotations

from typing import Any, Dict, Iterable, List, Optional, Tuple

from sqlalchemy import func
from sqlalchemy.orm import Session, joinedload

from app.models.connection import Connection, Stream
from app.models.platform import TableSchema
from app.models.source_destination import Destination, Source
from app.services.platform import connect_settings, lineage_places
from app.services.platform.connect_tables import POSTGRES, kind_of, schema_of
from app.services.platform.lineage_sql import CHANGED, SAME
from app.services.platform.lineage_steps import HIDES, Origin, follow

VECTORS = ("pgvector", "qdrant", "opensearch", "elasticsearch", "pinecone")
TEXT, EMBEDDING, READERS = "_cdc_text", "_cdc_embedding", "_cdc_readers"


def newest_schemas(db: Session, connection_ids: Iterable[Any]) -> Dict[Tuple[Any, str, str], TableSchema]:
    ids = list(connection_ids)
    if not ids:
        return {}
    newest = (db.query(func.max(TableSchema.schema_id)).filter(TableSchema.connection_id.in_(ids))
              .group_by(TableSchema.connection_id, TableSchema.source_schema, TableSchema.source_table))
    return {(s.connection_id, s.source_schema, s.source_table): s for s in db.query(TableSchema).filter(TableSchema.schema_id.in_(newest))}


def live(db: Session, bank_id: Any = ...) -> List[Tuple[Stream, Connection]]:
    """Every table of every connection that was started. Paused ones count: their rows are still there."""
    query = (db.query(Stream, Connection).join(Connection, Connection.connection_id == Stream.connection_id)
             .options(joinedload(Stream.connection).joinedload(Connection.source).joinedload(Source.connector_definition),
                      joinedload(Stream.connection).joinedload(Connection.destination).joinedload(Destination.connector_definition))
             .filter(Connection.is_deleted.is_(False), func.coalesce(Connection.status, "draft") != "draft"))
    if bank_id is not ...:
        query = query.filter(Connection.bank_id.is_(None) if bank_id is None else Connection.bank_id == bank_id)
    return query.order_by(Stream.stream_id).all()


def steps_of(stream: Stream) -> List[Dict[str, Any]]:
    found = (stream.transform_overrides or {}).get("transforms") if isinstance(stream.transform_overrides, dict) else None
    return found if isinstance(found, list) else []


def sent_columns(stream: Stream, source: Source, schema: Optional[TableSchema]) -> Tuple[List[Tuple[str, Optional[str]]], str]:
    """The columns as they are sent, and how that is known: sent | discovered | unknown."""
    if schema is not None:
        return [(c["name"], c.get("type")) for c in schema.columns or []], "sent"
    renames, chosen = stream.column_mapping or {}, stream.selected_columns
    for s in (source.discovery_cache or {}).get("schemas") or []:
        for t in (s.get("tables") or []) if s.get("schema_name") == (stream.source_schema_name or "") else []:
            if t.get("table_name") == stream.source_table_name and t.get("columns"):
                names = [c.get("column_name") or c.get("name") for c in t["columns"]]
                # The types of a discovery are the words of the source, not ours.
                return [(renames.get(n, n), None) for n in names if n and (not chosen or n in chosen)], "discovered"
    return [], "unknown"


def describe(stream: Stream, conn: Connection, schema: Optional[TableSchema]) -> Dict[str, Any]:
    source, dest = conn.source, conn.destination
    columns, known = sent_columns(stream, source, schema)
    original = {str(v).lower(): str(k) for k, v in (stream.column_mapping or {}).items() if v}
    made = follow(columns, steps_of(stream))
    home, table, kind = schema_of(stream, dest), stream.destination_table_name or stream.source_table_name, kind_of(dest)
    main, notes = made.columns, []
    if kind in VECTORS:
        main, notes = _in_a_vector_store(made.columns, connect_settings.of(dest.connection_config) or {}, home, table)
    targets = [_target(home, table, main, dest, original)]
    if kind in POSTGRES and made.children:
        notes.append("PostgreSQL destinations do not get child tables.")
    elif made.children:
        targets += [_target(home, c.table, c.columns, dest, original) for c in made.children]
    at = lineage_places.of_source(source, stream.source_schema_name, stream.source_table_name)
    return {
        "connection": {"id": str(conn.connection_id), "name": conn.connection_name},
        "enabled": bool(stream.is_enabled),
        "source": {"name": source.source_name, "kind": lineage_places.source_kind(source), "namespace": at.namespace, "dataset": at.name,
                   "table": f"{stream.source_schema_name or ''}.{stream.source_table_name}".strip("."), "known": known,
                   "columns": [{"name": original.get(n.lower(), n), "sent_as": n, "type": t} for n, t in columns]},
        "destination": {"name": dest.destination_name, "kind": kind},
        "steps": [_step_words(s) for s in steps_of(stream)],
        "targets": targets, "notes": notes,
    }


def _step_words(step: Any) -> Dict[str, Any]:
    """Enough to recognise a step. Texts inside an expression may be values of rows, so they are left out."""
    if not isinstance(step, dict):
        return {"type": "unknown"}
    return {k: step[k] for k in ("type", "column", "output_column", "strategy", "operation", "op", "to_type") if step.get(k)}


def _target(schema: str, table: str, columns: List[Origin], dest: Destination, original: Dict[str, str]) -> Dict[str, Any]:
    at = lineage_places.of_destination(dest, schema, table)
    return {"table_ref": f"{schema}.{table}".lower(), "namespace": at.namespace, "dataset": at.name, "columns": [
        {"name": c.name, "type": c.type, "steps": c.steps, "sure": c.sure, **({"why": c.why} if c.why else {}),
         "from": [{"column": original.get(n.lower(), n), "how": how} for n, how in c.inputs.items()]} for c in columns]}


def _lists(text: Any) -> Dict[str, List[str]]:
    """The same format as ``parseLists`` in platform-go/internal/connect/vectors/config.go."""
    out: Dict[str, List[str]] = {}
    for line in str(text or "").split("\n"):
        table, colon, names = line.partition(":")
        found = [n.strip() for n in (names if colon else line).split(",") if n.strip()]
        if found:
            out.setdefault(table.strip().lower() if colon else "", []).extend(found)
    return out


def _for(lists: Dict[str, List[str]], schema: str, table: str) -> List[str]:
    return next((lists[k] for k in (f"{schema}.{table}".lower(), table.lower()) if k in lists), lists.get("", []))


def _in_a_vector_store(columns: List[Origin], c: Dict[str, Any], schema: str, table: str) -> Tuple[List[Origin], List[str]]:
    is_ = lambda name: bool(name) and str(name).lower() in (table.lower(), f"{schema}.{table}".lower())  # noqa: E731
    rights = c.get("rights") or "access"
    if rights == "access" and is_(c.get("principals_table") or "principals"):
        return columns, ["This table only says who belongs to which group."]
    if (rights == "access" and is_(c.get("access_table") or "access")) or (rights == "table" and is_(c.get("rights_table"))):
        return columns, [f"This table only says who may see a document. It becomes {READERS} of the documents."]
    text = {n.lower() for n in _for(_lists(c.get("text_columns")), schema, table)}
    keep = {n.lower() for n in _for(_lists(c.get("keep_columns")), schema, table)}
    texts = [o for o in columns if o.name.lower() in text]
    kept = [o for o in columns if (o.name.lower() in keep if keep else o.name.lower() not in text)]
    notes = []
    if c.get("replace_personal"):
        notes.append(f"These personal values are taken out of the text before it is stored: {c['replace_personal']}. Names and addresses stay in it.")
    if rights == "column":
        kept += [_merged(READERS, [o for o in columns if o.name.lower() == str(c.get("rights_column") or "").lower()], "list")]
    if missing := text - {o.name.lower() for o in columns}:
        notes.append(f"The table has no column {', '.join(sorted(missing))}, which is named as text.")
    if not texts:
        return kept, notes
    return [_merged(TEXT, texts, "string"), _merged(EMBEDDING, texts, "list"), *kept], notes


def _merged(name: str, parts: List[Origin], kind: str) -> Origin:
    """One column made from several: the text of a document can come from its title and its body."""
    out = Origin(name, kind)
    for part in parts:
        for column, how in part.inputs.items():
            how = CHANGED if how == SAME else how
            out.inputs[column] = min(out.inputs.get(column, how), how, key=HIDES.__getitem__)
        out.steps = sorted({*out.steps, *part.steps})
        if not part.sure:
            out.sure, out.why = False, part.why
    return out
