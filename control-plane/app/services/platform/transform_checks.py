"""A change of the steps, keys or columns of a running connection is tried on sample rows before it is saved.

It is saved when the check found nothing, or when a person has seen what it found and said yes. A check
counts for exactly one change, from the settings of that moment to the asked ones, once, and for a day.
"""
from __future__ import annotations

import hashlib
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, NamedTuple, Optional, Set, Tuple
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.contracts import TransformCheck
from app.models.source_destination import Destination, Source
from app.services.platform import capture_columns, capture_outbox, evidence, lineage_graph, lineage_search, step_preview, transform_judge
from app.services.platform.access_tables import LIMITED
from app.services.platform.connect_tables import ref_of
from app.services.platform.transform_judge import Finding, Side

GOOD_FOR = timedelta(days=1)
PASSED, ASKS, CONFIRMED, REFUSED = "passed", "needs_person", "confirmed", "refused"


class Change(NamedTuple):
    schema: str
    table: str
    table_ref: str
    cursor: Optional[str]
    before: Optional[Side]  # None: the table is not copied yet
    after: Side
    tagged: Dict[str, Set[str]]  # limited tags of the table by column
    known: List[Tuple[str, Optional[str]]]  # columns, as the source names them, when no row can be read

    def digest(self, connection_id: UUID) -> str:
        body = {"connection": str(connection_id), "table": [self.schema, self.table, self.table_ref], "before": self.before and self.before.as_dict(),
                "after": self.after.as_dict(), "tagged": {c: sorted(t) for c, t in self.tagged.items()}}
        return hashlib.sha256(evidence.canonical(body).encode()).hexdigest()


def is_live(connection: Connection) -> bool:
    """Its rows are at the destination. A connection that was started and set back to a draft still counts."""
    return (connection.status or "draft") != "draft" or connection.initial_load_started_at is not None


def new_stream(connection: Connection, schema: Optional[str], table: str, dest_schema: Optional[str], dest_table: Optional[str]) -> Stream:
    """A table as ``add_stream`` would make it, only to look at. It is never stored."""
    dest = connection.destination
    return Stream(source_schema_name=schema or "", source_table_name=table, destination_table_name=dest_table or table, primary_keys=[], transform_overrides={},
                  destination_schema_name=dest_schema or dest.schema_name or (dest.connection_config or {}).get("namespace") or "public")


def side_of(db: Session, stream: Stream) -> Side:
    row = capture_columns.applied(db, [stream.stream_id]).get(stream.stream_id) if stream.stream_id else None
    choice = capture_columns.Choice(row.columns, dict(row.renames)) if row else capture_columns.EVERYTHING
    return Side(lineage_graph.steps_of(stream), [str(k) for k in stream.primary_keys or []], choice)


def with_asked(now: Side, asked: Dict[str, Any]) -> Side:
    """``asked``: the fields of a request that change a table; what it leaves out stays as it is."""
    try:
        choice = capture_columns.clean(asked.get("selected_columns", now.choice.columns), asked.get("column_mapping", now.choice.renames))
    except capture_columns.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    steps = (asked["transform_steps"] or {}).get("transforms") or [] if "transform_steps" in asked else now.steps
    return Side(steps, [str(k) for k in asked["primary_keys"] or []] if "primary_keys" in asked else now.keys, choice)


def change_of(db: Session, connection: Connection, stream: Stream, asked: Dict[str, Any], fresh: bool = False) -> Optional[Change]:
    """What there is to check, or None. ``fresh``: the table is being added, and ``stream`` holds what was asked."""
    if not is_live(connection):
        return None
    before = None if fresh else side_of(db, stream)
    after = with_asked(before or side_of(db, stream), asked)
    if before is not None and before.as_dict() == after.as_dict():
        return None
    ref = ref_of(stream, connection.destination)
    cursor = asked.get("cursor_field", stream.cursor_field)
    if before is None or before.choice != after.choice or before.steps != after.steps:
        _possible(db, connection, capture_columns.Table(stream.source_schema_name or "", stream.source_table_name, after.keys, after.steps, cursor, ref), after)
    if (after.steps or not after.choice.is_everything()) and capture_outbox.rows(db, [stream.stream_id]):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="This table is read as events (outbox), so it takes no steps and no choice of columns.")
    tagged = {column: found for (table, column), tags in lineage_search.tags(db, connection.bank_id).items() if table == ref and (found := tags & set(LIMITED))}
    if fresh and not after.steps and not tagged:
        return None  # a plain copy
    return Change(stream.source_schema_name or "", stream.source_table_name, ref, cursor, before, after, tagged,
                  _known(db, connection, stream, before or after, after, tagged))


def _possible(db: Session, connection: Connection, table: capture_columns.Table, after: Side) -> None:
    """What can never be saved is refused with its reason, before anybody is asked to decide about it."""
    try:
        capture_columns.check(db, connection.source, connection.destination, after.choice, table, connection.bank_id)
    except capture_columns.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc


def _known(db: Session, connection: Connection, stream: Stream, before: Side, after: Side, tagged: Dict[str, Set[str]]) -> List[Tuple[str, Optional[str]]]:
    schema = lineage_graph.newest_schemas(db, [connection.connection_id]).get((connection.connection_id, stream.source_schema_name or "", stream.source_table_name))
    sent, _ = lineage_graph.sent_columns(stream, connection.source, schema)
    original = {new: old for old, new in before.choice.renames.items()}
    found = {original.get(name, name): kind for name, kind in sent}
    # A column that nobody has told us about must still be judged when it is tagged or used
    for name in [*(before.choice.columns or []), *(after.choice.columns or []), *([] if found else sorted(tagged))]:
        found.setdefault(original.get(name, name), None)
    return list(found.items())


# ---------------------------------------------------------------- trying it
def run(db: Session, connection: Connection, change: Change, user_id: UUID) -> TransformCheck:
    """Reads sample rows, which can take half a minute: nothing may be locked by the caller."""
    refused, findings, rows = _tried(connection.source, connection.destination, change)
    row = TransformCheck(connection_id=connection.connection_id, source_schema=change.schema, source_table=change.table, digest=change.digest(connection.connection_id),
                         status=REFUSED if refused else ASKS if any(f.asks for f in findings) else PASSED, findings=[f._asdict() for f in findings],
                         sample_rows=rows, bank_id=connection.bank_id, sub_tenant_id=connection.sub_tenant_id, created_by=user_id)
    db.add(row)
    db.flush()
    return row


def _tried(source: Source, dest: Destination, change: Change) -> Tuple[bool, List[Finding], int]:
    before, after, columns = change.before, change.after, change.known
    findings, own, count = [], [], 0
    try:
        sample = step_preview.read(source, _table(change, after), step_preview.MOST_ROWS)
        own, columns = sample.keys, [(c["name"], c["type"]) for c in sample.columns] or columns
        new = step_preview.try_on(dest, _table(change, after), sample, after.steps)
        if new["refused"]:
            return True, [Finding("refused", f"These settings cannot run, the connection would stop: {new['refused']}")], 0
        count = new["counts"]["read"]
        if count:
            findings = transform_judge.judge(_today(dest, change, sample), new, fresh=before is None)
        else:
            findings = [Finding("not_tried", "The source has no rows to try this on" + ("." if new["complete"] else " in time."))]
    except step_preview.NoPreview as exc:
        findings = [Finding("not_tried", f"This could not be tried on rows. {exc}")]
    return False, [*transform_judge.readable(before, after, columns, change.tagged), *transform_judge.keys(before, after, own), *findings], count


def _today(dest: Destination, change: Change, sample: Any) -> Optional[Dict[str, Any]]:
    """What the settings of today make of the same rows. None: they cannot run, or the table is new."""
    if change.before is None:
        return None
    try:
        return step_preview.try_on(dest, _table(change, change.before), sample, change.before.steps)
    except step_preview.Unavailable:
        raise
    except step_preview.NoPreview:
        return None


def _table(change: Change, side: Side) -> step_preview.Table:
    return step_preview.Table(change.schema, change.table, side.keys, change.cursor, side.choice.columns, side.choice.renames)


# ---------------------------------------------------------------- the decision
def usable(db: Session, connection_id: UUID, digest: str, lock: bool = False) -> Optional[TransformCheck]:
    """The newest check of exactly this change that can still be used."""
    query = db.query(TransformCheck).filter(
        TransformCheck.connection_id == connection_id, TransformCheck.digest == digest, TransformCheck.used_at.is_(None),
        TransformCheck.created_at > datetime.now(timezone.utc) - GOOD_FOR).order_by(TransformCheck.created_at.desc())
    return (query.with_for_update() if lock else query).first()


def confirm(db: Session, row: TransformCheck, connection: Connection, user_id: UUID) -> None:
    """The caller commits."""
    row.status, row.confirmed_by, row.confirmed_at = CONFIRMED, user_id, datetime.now(timezone.utc)
    evidence.append(db, bank_id=connection.bank_id, actor=f"user:{user_id}", kind="transform_check", subject=f"{row.source_schema}.{row.source_table}".strip("."),
                    body={"connection": str(row.connection_id), "check": str(row.check_id), "digest": row.digest, "rows_tried": row.sample_rows,
                          "confirmed": [f["text"] for f in row.findings if f["asks"]]})


def require(db: Session, connection: Connection, stream: Stream, asked: Dict[str, Any], fresh: bool = False) -> None:
    """Refuses to save a change that was not checked. Uses the check up; the caller commits both together."""
    change = change_of(db, connection, stream, asked, fresh)
    if change is None:
        return
    row = usable(db, connection.connection_id, change.digest(connection.connection_id), lock=True)
    if row is None or row.status not in (PASSED, CONFIRMED):
        why = ("cannot run" if row is not None and row.status == REFUSED else
               "has to be confirmed by a person first" if row is not None else "has to be checked first, because the connection is running")
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"The change of {change.table_ref} {why}. Open the connection, choose Edit and save it there.")
    row.used_at = datetime.now(timezone.utc)
