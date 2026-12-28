"""Outbox tables. The application writes one row per event; each row is copied, once, into the destination table that
its routing column names, with the fields of its payload as columns. Changes, deletes and truncates of the outbox are
not copied: the application may mark or remove rows as it likes."""
from __future__ import annotations

import hashlib
import re
from typing import Any, Dict, List, NamedTuple, Optional, Sequence, Tuple
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app import connectors
from app.models.capture_outbox import CaptureOutbox, CaptureOutboxTable
from app.models.connection import Connection, Stream
from app.models.platform import ColumnTag
from app.models.system import Alert
from app.services.platform import capture_columns, capture_loads, privacy_sealed
from app.services.platform.privacy_tables import stream_target

MOST_TABLES = 100  # per outbox table: a routing column with a value of its own on every row would never end
NAME_LIMIT = 63
PREFIX = re.compile(r"^[a-z0-9_]{1,40}$")


class Refused(ValueError):
    pass


def default_prefix(stream: Stream) -> str:
    base = re.sub(r"[^a-z0-9_]", "_", (stream.destination_table_name or stream.source_table_name).lower())
    return f"{base[:39]}_"


def routed_name(prefix: str, value: str) -> str:
    """A table name for a value. Values that differ in more than the case never get the same name."""
    lower = value.lower()
    safe = re.sub(r"[^a-z0-9_]", "_", lower)
    name = prefix + safe
    if safe == lower and len(name) <= NAME_LIMIT:
        return name
    return f"{name[:NAME_LIMIT - 9]}_{hashlib.sha256(lower.encode()).hexdigest()[:8]}"


def why_not(connection: Connection, stream: Stream) -> Optional[str]:
    """Why this table of this connection cannot be read as events, or None."""
    kind = capture_loads.kind_of(connection.source)
    if connectors.find("source", kind):
        return "Event tables can be read from PostgreSQL, MySQL, MariaDB and MongoDB only."
    if not capture_loads.loaded_between(connection.source, connection.destination):
        return ("This needs the capture worker for the first copy and for the changes. An administrator can set "
                "CAPTURE_FIRST_LOAD for this type of source; a PostgreSQL destination needs snapshot mode transform_worker.")
    if capture_columns.table_of(stream).steps:
        return "Remove the transform steps of this table first: they are written for one table, not for one per kind of event."
    return None


def check(db: Session, connection: Connection, stream: Stream, route: str, payload: str) -> None:
    reason = why_not(connection, stream)
    if reason:
        raise Refused(reason)
    if route == payload:
        raise Refused("The routing column and the payload column must be two different columns.")
    if stream.selected_columns or stream.column_mapping or capture_columns.applied(db, [stream.stream_id]):
        raise Refused("Copy every column of this table under its own name first: events are built from the whole row.")
    table = capture_columns.table_of(stream)
    known = {c.get("column_name") for c in capture_columns.source_columns(connection.source, table.schema, table.name)}
    missing = [name for name in (route, payload) if known and name not in known]
    if missing:
        raise Refused(f"{table.name} has no column {' or '.join(missing)}.")
    if payload in table.keys:
        raise Refused("The payload column cannot be a key column.")
    tagged = db.query(ColumnTag.column_name).filter(ColumnTag.table_ref == stream_target(stream, connection.destination),
                                                    ColumnTag.tag != "none").first()
    if tagged:
        raise Refused(f"Columns of this table carry protection tags, for example '{tagged[0]}'. The event tables would not have these "
                      "rules. Remove the tags here and tag the columns of the event tables when they appear.")
    if privacy_sealed.plan_for(db, connection.bank_id, stream_target(stream, connection.destination)):
        raise Refused("Columns of this table are or were stored encrypted. The event tables would hold the same values in clear.")


def rows(db: Session, stream_ids: Sequence[UUID]) -> Dict[UUID, CaptureOutbox]:
    if not stream_ids:
        return {}
    return {r.stream_id: r for r in db.query(CaptureOutbox).filter(CaptureOutbox.stream_id.in_(list(stream_ids))).all()}


def for_worker(row: Optional[CaptureOutbox]) -> Optional[Dict[str, str]]:
    if row is None:
        return None
    return {"route_column": row.route_column, "payload_column": row.payload_column,
            "version": f"{row.table_prefix}{row.updated_at.isoformat() if row.updated_at else ''}"}


def require_applied(found: Dict[UUID, CaptureOutbox], routes_events: bool) -> None:
    """A worker that would copy the outbox table as it is gets no route."""
    if found and not routes_events:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=(
            "A table of this source is read as events (outbox), which this capture worker cannot do. "
            "Use the capture worker of this version with event format 2."))


class Routed(NamedTuple):
    table: str
    full: bool  # no further tables: the worker stops asking


def table_for(db: Session, row: CaptureOutbox, connection: Connection, stream: Stream, value: str) -> Routed:
    """The destination table for one value of the routing column. Rows that cannot get their own table stay in the
    table of the stream, and an alert says why."""
    base = stream.destination_table_name or stream.source_table_name
    if not value:
        return Routed(base, False)
    name = routed_name(row.table_prefix, value)
    if db.get(CaptureOutboxTable, (row.stream_id, name)):
        return Routed(name, False)
    wanted = f"{stream_target(stream, connection.destination).rsplit('.', 1)[0]}.{name}"
    others = db.query(Stream).join(Connection, Connection.connection_id == Stream.connection_id).filter(
        Connection.destination_id == connection.destination_id, Connection.is_deleted.is_(False), Stream.stream_id != stream.stream_id)
    if any(stream_target(other, connection.destination) == wanted for other in others.all()):
        _alert(db, connection, "outbox_name_taken", f"Events kept in {base}: {name} is another table",
               f"Events of '{value[:100]}' would go to {name}, which another table of this destination already fills. They are kept "
               f"in {base}. Choose another prefix for the event tables.")
        return Routed(base, False)
    if db.query(func.count()).select_from(CaptureOutboxTable).filter(CaptureOutboxTable.stream_id == row.stream_id).scalar() >= MOST_TABLES:
        _alert(db, connection, "outbox_too_many_tables", f"Events kept in {base}: {MOST_TABLES} event tables exist",
               f"The column {row.route_column} of {stream.source_table_name} has more than {MOST_TABLES} values. Events of further "
               f"values are kept in {base}. Route by a column that names the kind of event, not the single one.")
        return Routed(base, True)
    db.execute(pg_insert(CaptureOutboxTable).values(stream_id=row.stream_id, table_name=name, connection_id=connection.connection_id,
                                                    route_value=value[:500]).on_conflict_do_nothing())
    db.commit()
    return Routed(name, False)


def _alert(db: Session, connection: Connection, kind: str, title: str, message: str) -> None:
    if db.query(Alert).filter(Alert.connection_id == connection.connection_id, Alert.alert_type == kind, Alert.resolved.is_(False)).first():
        return
    db.add(Alert(connection_id=connection.connection_id, bank_id=connection.bank_id, sub_tenant_id=connection.sub_tenant_id,
                 alert_type=kind, severity="warning", title=title[:500], message=message, alert_context={}))
    db.commit()


def routed_tables(db: Session, bank_id: Optional[UUID]) -> List[Tuple[UUID, UUID, UUID, str]]:
    """(connection, stream, destination, "schema.table") of every table that events were sent to, for erasure and comparison."""
    found = (db.query(CaptureOutboxTable, Stream, Connection)
             .join(Stream, Stream.stream_id == CaptureOutboxTable.stream_id)
             .join(Connection, Connection.connection_id == Stream.connection_id)
             .filter(Connection.bank_id == bank_id, Connection.is_deleted.is_(False)).all())
    return [(c.connection_id, s.stream_id, c.destination_id,
             f"{stream_target(s, c.destination).rsplit('.', 1)[0]}.{t.table_name}".lower()) for t, s, c in found]


def settings_of(row: CaptureOutbox) -> Dict[str, Any]:
    return {"route_column": row.route_column, "payload_column": row.payload_column, "table_prefix": row.table_prefix}
