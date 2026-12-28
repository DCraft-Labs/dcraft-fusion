"""Looks for personal data without being asked: in new tables, in tables with new columns, and again now and then.

``lakeops`` reads the samples. This module decides which tables are due, remembers what was scanned
and says loudly when a scan does not happen.
"""
from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Set
from uuid import UUID

from pydantic import BaseModel, Field, ValidationError
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.governance import PersonalScan
from app.models.platform import ColumnTag, LakeTableStat, ModuleSetting, PlatformJob, TableRule, TableSchema
from app.models.source_destination import Destination
from app.models.system import Alert
from app.services.platform import access_alerts, jobs
from app.services.platform import upkeep_destinations as destinations
from app.services.platform.access_tables import mine

KIND = "scan_personal"
FOUND, NOT_SCANNED = "personal_data_found", "personal_data_not_scanned"
MOST_OPEN = 10  # per customer, so that a new customer with many tables does not fill the queue
ARRIVES = timedelta(minutes=10)  # a new column is announced before its first rows are in the lake
AGAIN_EMPTY = timedelta(days=1)
AGAIN_FAILED = timedelta(hours=6)
TOO_LONG = timedelta(hours=6)
SHOWN = 20


class ScanSettings(BaseModel):
    """Options of the access module. Unknown ones belong to others."""

    scan_new: bool = True
    scan_again_days: int = Field(30, ge=1, le=3650)


def settings_of(db: Session, bank_id: Optional[UUID]) -> ScanSettings:
    row = mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "access").first()
    try:
        return ScanSettings(**((row.options if row else None) or {}))
    except ValidationError:
        return ScanSettings()  # what cannot be read must not switch the scans off


@dataclass
class Table:
    ref: str
    destination_id: Optional[UUID] = None
    destination: Optional[str] = None
    connection_id: Optional[UUID] = None
    cannot: Optional[str] = None  # why nobody can scan it here
    last: Optional[PersonalScan] = None
    job: Optional[PlatformJob] = None  # the newest one
    columns: Set[str] = field(default_factory=set)  # known from elsewhere, newer than the last scan

    @property
    def new_columns(self) -> List[str]:
        return sorted(self.columns - set(self.last.columns)) if self.last else []

    @property
    def state(self) -> str:
        if self.cannot:
            return "cannot"
        if self.job is not None and self.job.status in ("queued", "running"):
            return "waiting" if self.job.status == "queued" else "running"
        if self.job is not None and self.job.status == "failed" and not (self.last and self.last.scanned_at >= self.job.finished_at):
            return "failed"
        return "done" if self.last else "never"


def tables_of(db: Session, bank_id: Optional[UUID]) -> Dict[str, Table]:
    """Every table the customer copies somewhere, and tables a person named in a rule."""
    known = destinations.lake_tables(db, bank_id)
    names = {d.destination_id: d for d in mine(db.query(Destination), Destination, bank_id).filter(Destination.is_deleted.is_(False))}
    out = {ref: Table(ref, place["destination_id"], connection_id=place["connection_id"]) for ref, place in known.items()}
    for rule in mine(db.query(TableRule), TableRule, bank_id):
        place = destinations.place_of(rule, known, db)
        out[rule.table_ref] = Table(rule.table_ref, place["destination_id"], connection_id=place["connection_id"])
    schemas = _schemas(db, bank_id)
    rows = (mine(db.query(Stream, Connection, Destination)
                 .join(Connection, Connection.connection_id == Stream.connection_id)
                 .join(Destination, Destination.destination_id == Connection.destination_id), Connection, bank_id)
            .filter(Stream.is_enabled.is_(True), Connection.is_deleted.is_(False), Destination.is_deleted.is_(False)))
    announced: Dict[str, List[TableSchema]] = {}
    for stream, conn, dest in rows:
        ref = destinations._lake_name(stream, dest)
        out.setdefault(ref, Table(ref, dest.destination_id, connection_id=conn.connection_id))
        schema = schemas.get((conn.connection_id, stream.source_schema_name, stream.source_table_name))
        if schema:
            announced.setdefault(ref, []).append(schema)
    for table in out.values():
        dest = names.get(table.destination_id)
        table.destination = dest.destination_name if dest else None
        if dest is None:
            table.cannot = "It is not known where this table is"
        elif not destinations.is_lake(dest):
            table.cannot = "Only tables in a lake can be scanned. Tag the columns by hand"
    _fill(db, bank_id, out, announced)
    return dict(sorted(out.items()))


def _schemas(db: Session, bank_id: Optional[UUID]) -> Dict[tuple, TableSchema]:
    """The newest column list of each source table."""
    rows = (mine(db.query(TableSchema), TableSchema, bank_id)
            .distinct(TableSchema.connection_id, TableSchema.source_schema, TableSchema.source_table)
            .order_by(TableSchema.connection_id, TableSchema.source_schema, TableSchema.source_table, TableSchema.schema_id.desc()))
    return {(r.connection_id, r.source_schema, r.source_table): r for r in rows}


def _fill(db: Session, bank_id: Optional[UUID], tables: Dict[str, Table], announced: Dict[str, List[TableSchema]]) -> None:
    for scan in mine(db.query(PersonalScan), PersonalScan, bank_id):
        if scan.table_ref in tables and scan.destination_id == tables[scan.table_ref].destination_id:
            tables[scan.table_ref].last = scan
    newest = (mine(db.query(PlatformJob), PlatformJob, bank_id).filter(PlatformJob.kind == KIND)
              .distinct(PlatformJob.table_ref).order_by(PlatformJob.table_ref, PlatformJob.created_at.desc()))
    for job in newest:
        table = tables.get(job.table_ref)
        if table and job.destination_id == table.destination_id:
            table.job = job
    for stat in mine(db.query(LakeTableStat), LakeTableStat, bank_id):
        table = tables.get(stat.table_ref)
        if table and table.last and stat.measured_at > table.last.scanned_at and stat.destination_id in (None, table.destination_id):
            table.columns.update(c.lower() for c in stat.column_bytes or {})
    for ref, schemas in announced.items():
        table = tables[ref]
        for schema in schemas:
            # The source may call a column otherwise than the lake, so an old list proves nothing.
            if table.last and schema.created_at + ARRIVES > table.last.scanned_at:
                table.columns.update(str(c.get("name", "")).lower() for c in schema.columns or [] if c.get("name"))


def is_due(table: Table, settings: ScanSettings, now: datetime) -> bool:
    if table.cannot or table.state in ("waiting", "running"):
        return False
    if table.state == "failed" and now - table.job.finished_at < AGAIN_FAILED:
        return False
    if table.last is None or table.new_columns:
        return True
    age = now - table.last.scanned_at
    return age >= timedelta(days=settings.scan_again_days) or (table.last.rows_read == 0 and age >= AGAIN_EMPTY)


def enqueue(db: Session, bank_id: Optional[UUID], ref: str, destination_id: UUID, connection_id: Optional[UUID],
            priority: int = 100) -> Optional[PlatformJob]:
    # It only reads, so it may run next to a job that rewrites the table.
    return jobs.enqueue(db, module="access", kind=KIND, bank_id=bank_id, table_ref=ref, destination_id=destination_id,
                        connection_id=connection_id, exclusive=False, max_attempts=3, priority=priority,
                        dedupe_key=f"{KIND}:{destination_id}:{ref}")


def queue_due(db: Session, bank_id: Optional[UUID]) -> int:
    """Queue what is due and tell about scans that did not happen. Commits."""
    settings, now = settings_of(db, bank_id), datetime.now(timezone.utc)
    tables = tables_of(db, bank_id)
    queued = 0
    if settings.scan_new:
        room = MOST_OPEN - sum(t.state in ("waiting", "running") for t in tables.values())
        due = sorted((t for t in tables.values() if is_due(t, settings, now)), key=lambda t: (t.last is not None, t.ref))
        for table in due[:max(room, 0)]:
            # After work that a person asked for.
            queued += enqueue(db, bank_id, table.ref, table.destination_id, table.connection_id, priority=200) is not None
    _tell(db, bank_id, tables, now)
    db.commit()
    return queued


def _tell(db: Session, bank_id: Optional[UUID], tables: Dict[str, Table], now: datetime) -> None:
    key = str(bank_id or "-")
    failed = [t.ref for t in tables.values() if t.state == "failed"]
    stuck = [t.ref for t in tables.values() if t.state == "waiting" and now - t.job.created_at > TOO_LONG]
    if not failed and not stuck:
        access_alerts.close(db, NOT_SCANNED, key, "The scans run again")
        return
    parts = []
    if failed:
        parts.append(f"The scan failed for {_some(failed)}.")
    if stuck:
        parts.append(f"The scan has been waiting for hours for {_some(stuck)}. Check that lakeops runs.")
    access_alerts.raise_(db, NOT_SCANNED, key, bank_id=bank_id, severity="warning",
                         title=f"{len(failed) + len(stuck)} tables were not checked for personal data",
                         message=" ".join(parts) + " Rules go on treating columns that nobody checked as personal.",
                         context={"tables": (failed + stuck)[:SHOWN]})


def _some(refs: List[str]) -> str:
    more = len(refs) - SHOWN
    return ", ".join(refs[:SHOWN]) + (f" and {more} more" if more > 0 else "")


def remember(db: Session, job: PlatformJob, columns: List[str], rows: int, complete: bool) -> None:
    """Joins the caller's transaction."""
    row = mine(db.query(PersonalScan), PersonalScan, job.bank_id).filter(PersonalScan.table_ref == job.table_ref.lower()).first()
    if row is None:
        row = PersonalScan(bank_id=job.bank_id, table_ref=job.table_ref.lower())
        db.add(row)
    row.destination_id, row.scanned_at = job.destination_id, datetime.now(timezone.utc)
    row.columns, row.rows_read, row.complete = sorted({c.lower() for c in columns}), rows, complete
    db.flush()


def tell_found(db: Session, bank_id: Optional[UUID], ref: str, new: List[ColumnTag], severe: bool) -> None:
    """One alert per day with every table where a scan suggested personal columns that were not known."""
    key = f"{bank_id or '-'}:{datetime.now(timezone.utc):%Y-%m-%d}"
    before = access_alerts.context_of(db, FOUND, key)
    tables: Dict[str, List[str]] = dict(before.get("tables") or {})
    tables[ref] = sorted(set(tables.get(ref, [])) | {t.column_name for t in new})[:SHOWN]
    lines = [f"{name}: {', '.join(columns)}" for name, columns in sorted(tables.items())]
    access_alerts.raise_(db, FOUND, key, bank_id=bank_id, severity="critical" if severe or before.get("severe") else "warning",
                         title=f"Personal data was found in {len(tables)} table{'s' * (len(tables) != 1)}",
                         message=f"{'; '.join(lines[:SHOWN])}{f' and {len(lines) - SHOWN} more tables' if len(lines) > SHOWN else ''}. "
                                 "Rules already treat these columns as personal. Confirm or correct the tags.",
                         context={"tables": tables, "severe": bool(severe or before.get("severe"))})


def close_settled(db: Session, bank_id: Optional[UUID]) -> None:
    """Close alerts about tables where a person has decided on every suggestion. Joins the caller's transaction."""
    waiting = {ref for (ref,) in mine(db.query(func.distinct(ColumnTag.table_ref)), ColumnTag, bank_id).filter(
        ColumnTag.set_by == "detector", ColumnTag.confirmed.is_(False), ColumnTag.tag == "personal")}
    for alert in mine(db.query(Alert), Alert, bank_id).filter(Alert.alert_type == FOUND, Alert.resolved.is_(False)):
        context: Dict[str, Any] = alert.alert_context or {}
        if not waiting.intersection(context.get("tables") or {}):
            access_alerts.close(db, FOUND, context.get("key", ""), "Every suggestion was confirmed or corrected")
