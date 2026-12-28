"""Columns that got a new name at the source.

PostgreSQL and SQL Server give every column a number that stays when its name changes, and MySQL
writes the statement into its log. The workers report both. MongoDB has fields and no columns, so
a renamed field looks like one that ended and another that began.
"""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, Iterable, List, Optional, Sequence, Tuple
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.models.capture_choices import CaptureColumns, CaptureTableColumns
from app.models.connection import Connection, Stream
from app.models.schema_evolution import SchemaChangeEvent

RENAMED = "column_renamed"
KEPT = 200  # renames remembered per table


def _row(db: Session, source_id: UUID, schema: str, table: str) -> CaptureTableColumns:
    key = {"source_id": source_id, "schema_name": schema or "", "table_name": table}
    db.execute(pg_insert(CaptureTableColumns).values(**key).on_conflict_do_nothing())
    return db.query(CaptureTableColumns).filter_by(**key).with_for_update().populate_existing().one()


def want_look(db: Session, source_id: UUID, schema: str, table: str) -> None:
    """Something changed: the schema watch compares the source soon, and not only once a day. The caller commits."""
    _row(db, source_id, schema, table).look_wanted_at = datetime.now(timezone.utc)
    db.flush()


def note_ids(db: Session, source_id: UUID, schema: str, table: str, ids: Dict[str, int]) -> List[Tuple[str, str]]:
    """The numbers of the columns as they are now. Returns the renames that they show. The caller commits."""
    row = _row(db, source_id, schema, table)
    if row.column_ids == ids:
        return []
    name_now = {number: name for name, number in ids.items()}
    pairs = [(old, name_now[number]) for old, number in row.column_ids.items() if name_now.get(number, old) != old]
    if row.column_ids:
        row.look_wanted_at = datetime.now(timezone.utc)
    row.column_ids = ids
    db.flush()
    return _add(db, row, pairs)


def note_renames(db: Session, source_id: UUID, schema: str, table: str, pairs: Sequence[Tuple[str, str]]) -> List[Tuple[str, str]]:
    """Renames that the source states itself. A log that is read again repeats them. The caller commits."""
    return _add(db, _row(db, source_id, schema, table), pairs) if pairs else []


def _add(db: Session, row: CaptureTableColumns, pairs: Iterable[Tuple[str, str]]) -> List[Tuple[str, str]]:
    known, added, now = list(row.renames), [], datetime.now(timezone.utc)
    for old, new in pairs:
        touching = [r for r in known if new in (r["from"], r["to"])]
        if touching and (touching[-1]["from"], touching[-1]["to"]) == (old, new):
            continue
        known.append({"from": old, "to": new, "at": now.isoformat()})
        added.append((old, new))
        db.add(SchemaChangeEvent(
            source_id=row.source_id, schema_name=row.schema_name, table_name=row.table_name, change_type=RENAMED, new_schema={},
            schema_diff={"renamed": {"from": old, "to": new}, "not_copied_by": not_copied_by(db, row.source_id, row.schema_name, row.table_name, new)},
            detected_at=now, detected_by="capture-worker", is_breaking=True, impact_assessment={}, status="pending"))
    if added:
        row.renames = known[-KEPT:]
        db.flush()
    return added


def not_copied_by(db: Session, source_id: UUID, schema: str, table: str, column: str) -> List[str]:
    """Connections that copy only chosen columns, and not this one. A person has to add it."""
    rows = (db.query(Connection.connection_name, CaptureColumns.columns)
            .join(Stream, Stream.connection_id == Connection.connection_id).join(CaptureColumns, CaptureColumns.stream_id == Stream.stream_id)
            .filter(Connection.source_id == source_id, Connection.is_deleted.is_(False), CaptureColumns.columns.isnot(None),
                    func.coalesce(Stream.source_schema_name, "") == (schema or ""), Stream.source_table_name == table)
            .order_by(Connection.connection_name))
    return [name for name, columns in rows if column not in columns]


def since(db: Session, source_id: UUID, schema: str, table: str, when: Optional[datetime]) -> Dict[str, str]:
    """Old name to newest name, of the renames after ``when``."""
    row = db.get(CaptureTableColumns, (source_id, schema or "", table), populate_existing=True)
    return newest(row.renames, when) if row else {}


def newest(renames: Sequence[Dict[str, Any]], when: Optional[datetime]) -> Dict[str, str]:
    out: Dict[str, str] = {}
    for r in renames:
        if when is not None and datetime.fromisoformat(r["at"]) < when:
            continue
        before = [old for old, new in out.items() if new == r["from"]]
        for old in before or [r["from"]]:
            out[old] = r["to"]
    return {old: new for old, new in out.items() if old != new}
