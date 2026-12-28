"""Tables that are kept with every version of their rows, and changes of several tables in one step.

A person chooses per table. The lake writer (``cdc-sink-go/history.go``) reads the choice about once a minute and appends
every change to ``<table>_changes``. A job of ``lakeops`` moves them into ``<table>_history``. The jobs go on when the
upkeep module is switched off, because the lake writer does too.

A table that was kept as history *instead of* its newest state stands still. When that ends, it has to be loaded again, and
only after the lake writer works with the new choice: otherwise the rows of the load would go into the history alone.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.platform import PlatformJob
from app.models.system import Alert
from app.schemas.platform import UpkeepSettings
from app.services.platform import capture_modes, capture_tables, connect_tables, evidence, jobs
from app.services.platform import upkeep_catalogs as catalogs, upkeep_destinations as destinations
from app.services.platform.upkeep_copies import CHANGES, HISTORY
from app.services.platform.upkeep_models import LakeTableHistory, LakeWriterOptions

log = logging.getLogger(__name__)

OFF, BESIDE, INSTEAD = "off", "beside", "instead"
JOB = "history"
EVERY = timedelta(minutes=5)
TIDY_CHANGES = timedelta(minutes=15)  # every commit of the lake writer makes a version of that table
LATE = timedelta(hours=2)
IN_FLIGHT = timedelta(minutes=10)  # what the lake writer had read before it learned of a change is written by then
KEEP_BEGINNING = timedelta(days=3)  # so long the first job may need the version of the table that the history begins with
FAILED, STALE = "lake_history_failed", "lake_history_reload"
# Newest versions of the table of changes. Nobody reads older ones.
CHANGES_SETTINGS = UpkeepSettings(keep_snapshots=5, keep_days=1, max_snapshots=100)


def _now() -> datetime:
    return datetime.now(timezone.utc)


def of_table(db: Session, connection_id: Optional[UUID], table_ref: str) -> Optional[LakeTableHistory]:
    if connection_id is None:
        return None
    return (db.query(LakeTableHistory).filter(LakeTableHistory.connection_id == connection_id,
                                              LakeTableHistory.table_ref == table_ref).first())


# --- What a person may choose


def refusal(db: Session, connection: Connection, table_ref: str, catalog: str, mode: str) -> Optional[str]:
    """Why a table cannot be kept that way."""
    if mode == OFF:
        return None
    reason = catalogs.refusal(catalog, JOB)
    if reason:
        return reason
    stream = stream_of(connection, table_ref)
    if stream is None:
        return "Only a table that a connection copies can be kept with its history, not one that a step splits off from it"
    if table_ref in destinations.shared_tables(db, connection.connection_id):
        return "Several connections write this table, and the order of their changes cannot be compared"
    if mode == INSTEAD and any(step.get("type") in ("json_flatten_child", "flatten_child_table") for step in _steps(stream)):
        return "A step splits rows of this table off into another one, which needs the table's newest state. Keep the history beside it"
    return None


def _steps(stream: Stream) -> List[Dict[str, Any]]:
    spec = stream.transform_overrides
    found = spec.get("transforms") if isinstance(spec, dict) else None
    return [s for s in found or [] if isinstance(s, dict)]


def stream_of(connection: Connection, table_ref: str) -> Optional[Stream]:
    return next((s for s in connection.streams
                 if s.is_enabled and connect_tables.ref_of(s, connection.destination) == table_ref), None)


def reload_refusal(db: Session, connection: Connection) -> Optional[str]:
    """Why the table could not be loaded again now, which has to follow when 'instead' ends."""
    from app.services.platform import capture_loads

    if not capture_loads.loaded_by_capture(connection):
        return "Single tables of this connection cannot be loaded again"
    if capture_modes.mode_of(db, connection) == capture_modes.CHANGES:
        return capture_modes.NOTHING_LOADED
    return None


def choose(db: Session, connection: Connection, table_ref: str, mode: str, user_id: Optional[UUID]) -> LakeTableHistory:
    """The caller has checked ``refusal``, writes the evidence and commits."""
    row = of_table(db, connection.connection_id, table_ref)
    if row is None:
        row = LakeTableHistory(connection_id=connection.connection_id, table_ref=table_ref, mode=OFF, run=0, taken_run=0,
                               reload_due=False, bank_id=connection.bank_id, sub_tenant_id=connection.sub_tenant_id, created_by=user_id)
        db.add(row)
    row.destination_id = connection.destination_id
    if row.mode != mode:
        # The table stands still from the moment the lake writer takes "instead" over.
        stood_still = row.reload_due or row.mode == INSTEAD
        row.mode, row.run, row.since, row.settled_at = mode, row.run + 1, _now(), None
        row.reload_due = stood_still and mode != INSTEAD
    db.flush()
    return row


# --- What the lake writer is told


def for_writer(db: Session, connection_id: UUID) -> Dict[str, Any]:
    """Part of the settings of a connection's destination. The lake writer works with what it was told from then on."""
    options = db.query(LakeWriterOptions).filter(LakeWriterOptions.connection_id == connection_id).first()
    rows = db.query(LakeTableHistory).filter(LakeTableHistory.connection_id == connection_id).all()
    if fresh := [row for row in rows if row.taken_run != row.run]:
        for row in fresh:
            row.taken_run, row.taken_at = row.run, _now()
        db.commit()
    return {"one_step": bool(options and options.one_step),
            "history": {row.table_ref: {"mode": row.mode, "run": row.run} for row in rows if row.mode != OFF}}


# --- What has to be done


def queue(db: Session) -> int:
    """Called about once a minute. One table that cannot be handled does not stop the others."""
    queued = 0
    for (row_id,) in db.query(LakeTableHistory.lake_table_history_id).all():
        try:
            row = db.query(LakeTableHistory).filter(LakeTableHistory.lake_table_history_id == row_id).first()
            conn = db.query(Connection).filter(Connection.connection_id == row.connection_id, Connection.is_deleted.is_(False)).first() if row else None
            if conn is not None and destinations.find_destination(db, row.destination_id) is not None:
                queued += _look_after(db, row, conn)
            db.commit()
        except Exception as exc:
            db.rollback()
            log.error("could not look after the history of a table: %s", type(exc).__name__)
    return queued


def last_job(db: Session, row: LakeTableHistory, kind: str = JOB, suffix: str = HISTORY) -> Optional[PlatformJob]:
    return (db.query(PlatformJob)
            .filter(PlatformJob.module == "upkeep", PlatformJob.kind == kind, PlatformJob.table_ref == row.table_ref + suffix,
                    PlatformJob.destination_id == row.destination_id, PlatformJob.finished_at.isnot(None))
            .order_by(PlatformJob.finished_at.desc()).first())


def _look_after(db: Session, row: LakeTableHistory, conn: Connection) -> int:
    if row.reload_due and row.taken_run == row.run:
        _load_again(db, row, conn)
    if row.taken_run == 0:
        return 0  # the lake writer does not know of it yet, so there is nothing to do
    now, last = _now(), last_job(db, row)
    more = False
    if last is not None:
        more = last.status == "succeeded" and bool((last.result or {}).get("more"))
        if last.status == "succeeded" and not more and row.taken_run == row.run and last.created_at > row.taken_at + IN_FLIGHT:
            row.settled_at = last.finished_at
        _tell(db, row, conn, last)
    if row.mode == OFF and row.settled_at is not None:
        return 0
    queued = 0
    if last is None or more or now - last.finished_at >= EVERY:
        queued += enqueue(db, row, JOB, HISTORY, {}, priority=60)
    tidied = last_job(db, row, "expire", CHANGES)
    if last is not None and (tidied is None or now - tidied.finished_at >= TIDY_CHANGES):
        queued += enqueue(db, row, "expire", CHANGES, CHANGES_SETTINGS.model_dump(include={"target_file_mb", "keep_snapshots", "keep_days", "max_snapshots"}))
    return queued


def enqueue(db: Session, row: LakeTableHistory, kind: str, suffix: str, payload: Dict[str, Any], priority: int = 100) -> bool:
    ref = row.table_ref + suffix
    return jobs.enqueue(db, module="upkeep", kind=kind, bank_id=row.bank_id, table_ref=ref, connection_id=row.connection_id,
                        destination_id=row.destination_id, payload=payload, priority=priority, lock_as=row.table_ref,
                        dedupe_key=f"upkeep:{kind}:{row.destination_id}:{ref}") is not None


def _load_again(db: Session, row: LakeTableHistory, conn: Connection) -> None:
    title, stream = f"{row.table_ref} is out of date", stream_of(conn, row.table_ref)
    if stream is None:
        row.reload_due = False  # nobody copies the table any more
        _alert(db, conn, STALE, title, None)
        return
    reason = reload_refusal(db, conn)
    if reason is None and conn.status == "active":
        capture_tables.request(db, conn, [stream], None)
        row.reload_due = False
        evidence.append(db, bank_id=row.bank_id, actor="service:upkeep", kind="history_reload", subject=row.table_ref, body={"run": row.run})
        _alert(db, conn, STALE, title, None)
        return
    _alert(db, conn, STALE, title, f"{row.table_ref} was kept only as history. It shows the rows of the day that began, until it is loaded again. "
           + (f"{reason}." if reason else "That starts by itself when the connection is active."))


def _tell(db: Session, row: LakeTableHistory, conn: Connection, last: PlatformJob) -> None:
    good = db.query(PlatformJob.finished_at).filter(
        PlatformJob.module == "upkeep", PlatformJob.kind == JOB, PlatformJob.status == "succeeded", PlatformJob.destination_id == row.destination_id,
        PlatformJob.table_ref == row.table_ref + HISTORY).order_by(PlatformJob.finished_at.desc()).first()
    message = None if last.status != "failed" else (
        f"The last job failed: {last.error or 'no reason was given'}. The changes wait in {row.table_ref}{CHANGES} and are not lost. "
        "It is tried again every few minutes.")
    _alert(db, conn, FAILED, f"The history of {row.table_ref} is not written", message,
           "critical" if good is None or _now() - good[0] > LATE else "warning")


def _alert(db: Session, conn: Connection, kind: str, title: str, message: Optional[str], severity: str = "warning") -> None:
    """One open alert for each table, which the title names. Without a message it is over."""
    title = title[:500]
    found = db.query(Alert).filter(Alert.connection_id == conn.connection_id, Alert.alert_type == kind, Alert.title == title,
                                   Alert.resolved.is_(False)).first()
    if message is None:
        if found is not None:
            found.resolved, found.resolved_at = True, _now()
        return
    if found is None:
        found = Alert(connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id, alert_type=kind,
                      title=title, resolved=False)
        db.add(found)
    found.severity, found.message = severity, message[:4000]


def beginning_needed(row: LakeTableHistory) -> bool:
    """While a history begins, the first version of the table it starts from must not be removed."""
    return row.mode != OFF and row.settled_at is None and _now() - row.since < KEEP_BEGINNING
