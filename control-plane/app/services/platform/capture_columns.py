"""Which columns of a table a connection copies, and under which names.

A choice is accepted only where the worker that reads the source applies it, so that a column
that is left out never leaves that worker. Everything else is refused here.
"""
from __future__ import annotations

import re
from datetime import datetime, timezone
from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Sequence
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.models.capture_choices import CaptureColumns
from app.models.connection import Connection, Stream
from app.models.platform import ColumnTag, TableRule, TableSchema
from app.models.source_destination import Destination, Source
from app.services.platform import capture_loads, capture_tables

MAX_NAME = 255


class Refused(Exception):
    """A choice that cannot be carried out. The text is for the person who made it."""


class Choice(NamedTuple):
    columns: Optional[List[str]]  # names at the source; None: all, also ones added later
    renames: Dict[str, str]

    def is_everything(self) -> bool:
        return self.columns is None and not self.renames

    def copies(self, column: str) -> bool:
        return self.columns is None or column in self.columns

    def name_of(self, column: str) -> str:
        return self.renames.get(column, column)


EVERYTHING = Choice(None, {})


class Table(NamedTuple):
    """What has to fit together with a choice."""
    schema: str
    name: str
    keys: List[str]  # as chosen in the connection; empty: the table's own
    steps: List[Dict[str, Any]]
    cursor: Optional[str]
    dest_ref: str


def table_of(stream: Stream) -> Table:
    overrides = stream.transform_overrides if isinstance(stream.transform_overrides, dict) else {}
    keys = stream.primary_keys or []
    return Table(stream.source_schema_name or "", stream.source_table_name, [str(k) for k in keys if k],
                 overrides.get("transforms") or [], stream.cursor_field,
                 f"{stream.destination_schema_name or ''}.{stream.destination_table_name}".lower())


def why_not(source: Optional[Source], destination: Optional[Destination]) -> Optional[str]:
    """Why columns cannot be chosen between these two, or None when they can."""
    if capture_loads.loaded_between(source, destination):
        return None
    return ("Columns cannot be left out or renamed on this connection: a part of it always copies every column. "
            "It works when the capture worker also does the first copy (setting CAPTURE_FIRST_LOAD), and not for "
            "PostgreSQL destinations that are written the older way (snapshot mode 'inline'). "
            "Hide a column with a mask step instead.")


def clean(selected: Any, mapping: Any) -> Choice:
    names = None if selected is None else list(dict.fromkeys(str(n) for n in selected))
    if names is not None and not names:
        raise Refused("Choose at least the key columns.")
    renames = {str(k): str(v).strip() for k, v in (mapping or {}).items()}
    return Choice(names, {k: v for k, v in renames.items() if v and k != v})


def source_columns(source: Source, schema: str, table: str) -> List[Dict[str, Any]]:
    """The columns found when the source was last looked at. Empty: not known."""
    for s in (source.discovery_cache or {}).get("schemas") or []:
        if s.get("schema_name") == schema:
            for t in s.get("tables") or []:
                if t.get("table_name") == table:
                    return t.get("columns") or []
    return []


def check(db: Session, source: Source, destination: Destination, choice: Choice, table: Table, bank_id: Optional[UUID]) -> None:
    """Refuses a choice that would lose the key, the person key or a column that something else uses."""
    if choice.is_everything():
        return
    reason = why_not(source, destination)
    if reason:
        raise Refused(reason)
    documents = (source.connector_definition.connector_type or "").lower() in ("mongodb", "mongo")
    found = source_columns(source, table.schema, table.name)
    known = [c["column_name"] for c in found]
    named = set(choice.columns or []) | set(choice.renames)
    if documents:
        nested = sorted(n for n in named if "." in n)
        if nested:
            raise Refused(f"Only fields at the top of a document can be chosen, not {nested[0]}.")
    elif known:
        unknown = sorted(named - set(known))
        if unknown:
            raise Refused(f"The source table has no column called {unknown[0]}.")
    unused = sorted(set(choice.renames) - set(choice.columns)) if choice.columns is not None else []
    if unused:
        raise Refused(f"{unused[0]} has a new name but is not copied. Copy it, or take the new name away.")
    own_keys = ["_id"] if documents else [c["column_name"] for c in found if c.get("is_primary_key")]
    for key in table.keys or own_keys:
        if not choice.copies(key):
            raise Refused(f"{key} is a key column. Rows cannot be told apart without it, so it must be copied.")
        if key in choice.renames:
            raise Refused(f"{key} is a key column and keeps its name.")
    if table.cursor and not choice.copies(table.cursor):
        raise Refused(f"New rows are found by {table.cursor}, so it must be copied.")
    _check_names(choice, choice.columns if choice.columns is not None else known)
    copied = None if choice.columns is None else {choice.name_of(c) for c in choice.columns}
    gone = _names_gone(choice, known)
    _check_steps(table.steps, copied, gone)
    rule = db.query(TableRule.person_key).filter(
        TableRule.table_ref == table.dest_ref, TableRule.bank_id == bank_id, TableRule.person_key.isnot(None)).first()
    if rule and _is_missing(rule.person_key, copied, gone):
        raise Refused(f"{rule.person_key} says which person a row belongs to. Without it a person's data could not be "
                      "found or erased, so it must be copied under this name.")


def _check_names(choice: Choice, columns: Iterable[str]) -> None:
    taken: Dict[str, str] = {}
    for column in list(columns) + [c for c in choice.renames if c not in columns]:
        name = choice.name_of(column)
        if len(name) > MAX_NAME or not name.isprintable() or '"' in name or "`" in name or name.lower().startswith("_cdc_"):
            if column in choice.renames:
                raise Refused(f"'{name[:MAX_NAME]}' cannot be the name of a column.")
        if taken.setdefault(name.lower(), column) != column and choice.renames:
            raise Refused(f"{taken[name.lower()]} and {column} would both be called {name}. Give one of them another name.")


def _names_gone(choice: Choice, known: Sequence[str]) -> set:
    """Names that exist at the source and mean nothing, or something else, at the destination."""
    out = {c for c in known if not choice.copies(c)} | {c for c in choice.renames}
    return {c.lower() for c in out} - {v.lower() for v in choice.renames.values()}


def _is_missing(name: str, copied: Optional[set], gone: set) -> bool:
    return name.lower() in gone or (copied is not None and name.lower() not in {c.lower() for c in copied})


def _check_steps(steps: List[Dict[str, Any]], copied: Optional[set], gone: set) -> None:
    made, parts = {"expr_result"}, ()  # columns of earlier steps; those of a split column begin with its name
    for number, step in enumerate(steps, 1):
        column = str(step.get("column") or "").lower()
        if column and column not in made and not column.startswith(parts) and _is_missing(column, copied, gone):
            raise Refused(f"Transform step {number} uses {step['column']}, which is not copied under that name. Change the step first.")
        words = {w.lower() for w in re.findall(r"[A-Za-z_]\w*", str(step.get("expression") or ""))}
        lost = sorted((words & gone) - made)
        if lost:
            raise Refused(f"The formula of transform step {number} uses {lost[0]}, which is not copied under that name. Change the step first.")
        others = step.get("output_columns")
        made.update(str(v).lower() for v in [step.get("output_column"), *(others.values() if isinstance(others, dict) else [])] if v)
        parts += (f"{column}_",) if column else ()


def applied(db: Session, stream_ids: Sequence[UUID]) -> Dict[UUID, CaptureColumns]:
    return {row.stream_id: row for row in db.query(CaptureColumns).filter(CaptureColumns.stream_id.in_(stream_ids))}


def of_table(db: Session, connection_id: UUID, schema: str, table: str) -> Optional[CaptureColumns]:
    return (db.query(CaptureColumns).join(Stream, Stream.stream_id == CaptureColumns.stream_id)
            .filter(Stream.connection_id == connection_id, func.coalesce(Stream.source_schema_name, "") == (schema or ""),
                    Stream.source_table_name == table).first())


def source_of(row: Optional[CaptureColumns], name: Optional[str]) -> Optional[str]:
    """The source column behind a name at the destination."""
    renames = row.renames if row else {}
    return next((old for old, new in renames.items() if new == name), name)


def name_sent(row: Optional[CaptureColumns], name: str) -> str:
    """What a source column is called at the destination."""
    return row.renames.get(name, name) if row else name


def names_sent(row: Optional[CaptureColumns], columns: Optional[List[str]]) -> Optional[List[str]]:
    """Lower-case names of the columns that are sent, at the source and at the destination: rules may
    know a column under either. ``columns`` are those known without the choice."""
    if row is None or (row.columns is None and columns is None):
        return columns
    sent = row.columns if row.columns is not None else [*columns, *row.renames]
    return sorted({n.lower() for c in sent for n in (c, row.renames.get(c, c))})


def for_worker(row: Optional[CaptureColumns]) -> Optional[Dict[str, Any]]:
    if row is None or (row.columns is None and not row.renames and not row.emptied):
        return None
    return {"columns": row.columns, "renames": row.renames, "emptied": row.emptied}


def require_applied(rows: Iterable[Optional[CaptureColumns]], told: bool) -> None:
    """A worker of an older version would copy every column. It gets an error instead, holds its events and tries again."""
    if not told and any(for_worker(row) for row in rows):
        raise HTTPException(status.HTTP_409_CONFLICT, detail=(
            "A connection of this table leaves columns out or renames them, which this worker does not know. Update the worker."))


def require_path(db: Session, connection: Connection) -> None:
    """Before a connection starts: settings may have changed since its columns were chosen."""
    reason = why_not(connection.source, connection.destination)
    if reason and any(for_worker(row) for row in applied(db, [s.stream_id for s in connection.streams]).values()):
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"This connection leaves columns out or renames them. {reason}")


def _streams_to(db: Session, table_ref: str, bank_id: Optional[UUID]) -> List[Stream]:
    schema = func.coalesce(Stream.destination_schema_name, "")
    return (db.query(Stream).join(Connection, Connection.connection_id == Stream.connection_id)
            .filter(Connection.is_deleted.is_(False), Connection.bank_id == bank_id,
                    func.lower(schema + "." + Stream.destination_table_name) == table_ref.lower()).all())


def left_out(db: Session, table_ref: str, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """What the connections to a table leave out on purpose: columns of the source that never leave the
    capture worker, and columns of the destination that were filled earlier and are empty now."""
    streams, found = _streams_to(db, table_ref, bank_id), []
    rows = applied(db, [s.stream_id for s in streams])
    for stream in streams:
        if (row := rows.get(stream.stream_id)) is None:
            continue
        known = [c["column_name"] for c in source_columns(db.get(Source, stream.connection.source_id), stream.source_schema_name or "", stream.source_table_name)]
        columns, emptied = [c for c in known if row.columns is not None and c not in row.columns], [c["name"] for c in row.emptied]
        if columns or emptied:
            found.append({"connection_id": stream.connection_id, "connection_name": stream.connection.connection_name, "columns": columns, "emptied": emptied})
    return found


def refuse_person_key(db: Session, table_ref: str, person_key: Optional[str], bank_id: Optional[UUID]) -> None:
    """A person key must be a column that every connection to this table copies."""
    if not person_key:
        return
    streams = _streams_to(db, table_ref, bank_id)
    rows = applied(db, [s.stream_id for s in streams])
    for stream in streams:
        if (row := rows.get(stream.stream_id)) is None:
            continue
        choice = Choice(row.columns, row.renames)
        source = db.get(Source, stream.connection.source_id)
        known = [c["column_name"] for c in source_columns(source, stream.source_schema_name or "", stream.source_table_name)]
        copied = None if choice.columns is None else {choice.name_of(c) for c in choice.columns}
        if _is_missing(person_key, copied, _names_gone(choice, known)):
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=(
                f"The connection '{stream.connection.connection_name}' does not copy a column called {person_key} to this table."))


def save(db: Session, stream: Stream, choice: Choice, user_id: Optional[UUID], bank_id: Optional[UUID]) -> bool:
    """Stores a checked choice for the workers. True when it differs from the one before; the
    caller then has the table loaded again. The caller commits."""
    row = db.get(CaptureColumns, stream.stream_id)
    before = Choice(row.columns, dict(row.renames)) if row else EVERYTHING
    stream.selected_columns, stream.column_mapping = choice.columns, choice.renames
    if before.renames == choice.renames and (None if before.columns is None else set(before.columns)) == (
            None if choice.columns is None else set(choice.columns)):
        return False
    values = {"columns": choice.columns, "renames": choice.renames, "updated_by": user_id, "updated_at": datetime.now(timezone.utc),
              "emptied": _emptied(db, stream, before, choice, list(row.emptied) if row else [])}
    db.execute(pg_insert(CaptureColumns).values(stream_id=stream.stream_id, **values)
               .on_conflict_do_update(index_elements=["stream_id"], set_=values))
    _tags_follow(db, table_of(stream).dest_ref, before, choice, bank_id)
    return True


def _emptied(db: Session, stream: Stream, before: Choice, now: Choice, already: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    """Columns that the destination has from an earlier choice. They are sent as null from now on."""
    seen = {str(c["name"]): c for c in already}
    versions = db.query(TableSchema.columns).filter(
        TableSchema.connection_id == stream.connection_id, TableSchema.source_schema == (stream.source_schema_name or ""),
        TableSchema.source_table == stream.source_table_name).order_by(TableSchema.schema_id)
    for (columns,) in versions:
        seen.update({str(c["name"]): c for c in columns or []})
    if now.columns is not None:
        names = {now.name_of(c).lower() for c in now.columns}
        lost = [c for name, c in seen.items() if name.lower() not in names]
    else:
        names = {v.lower() for v in now.renames.values()}
        maybe = set(now.renames) | set(before.renames.values()) | {str(c["name"]) for c in already}
        lost = [c for name, c in seen.items() if name in maybe and name.lower() not in names]
    return [{**c, "nullable": True} for c in lost]


def _tags_follow(db: Session, table_ref: str, before: Choice, now: Choice, bank_id: Optional[UUID]) -> None:
    """A column with a new name keeps what is known about it, or its values would be shown unmasked."""
    for column in set(before.renames) | set(now.renames):
        old, new = before.name_of(column), now.name_of(column)
        if old == new or not now.copies(column):
            continue
        mine = [ColumnTag.table_ref == table_ref, ColumnTag.bank_id == bank_id]
        if db.query(ColumnTag.column_tag_id).filter(*mine, ColumnTag.column_name == new).first():
            continue
        for tag in db.query(ColumnTag).filter(*mine, ColumnTag.column_name == old):
            db.add(ColumnTag(table_ref=table_ref, column_name=new, tag=tag.tag, kind=tag.kind, set_by=tag.set_by,
                             confirmed=tag.confirmed, bank_id=bank_id, created_by=tag.created_by))


def choose(db: Session, connection: Connection, source: Source, destination: Destination, stream: Stream,
           asked: Dict[str, Any], user_id: Optional[UUID]) -> None:
    """Checks and stores the choice of a new or changed table. ``asked`` holds what the request said:
    selected_columns, column_mapping. What it leaves out stays as it is. The caller commits."""
    db.flush()
    row = db.get(CaptureColumns, stream.stream_id)
    selected = asked.get("selected_columns", row.columns if row else None)
    mapping = asked.get("column_mapping", row.renames if row else None)
    try:
        choice = clean(selected, mapping)
        check(db, source, destination, choice, table_of(stream), connection.bank_id)
    except Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    if asked and save(db, stream, choice, user_id, connection.bank_id) and connection.initial_load_started_at:
        capture_tables.request(db, connection, [stream], user_id)
