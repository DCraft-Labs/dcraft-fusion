"""Warns before a source deletes a part of its log that was not read yet.

The worker reports up to what time it has read. How long the source keeps its log is asked here,
or reported by the worker of the connect service. When nobody reads any more, the time left still
shrinks, so the warning also comes for a paused connection or a worker that is down. PostgreSQL
keeps its log until it was read, see ``capture_slots``.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import List, NamedTuple, Optional
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.models.capture import CaptureSlot
from app.models.capture_choices import CaptureLog
from app.models.connection import Connection
from app.models.source_destination import Source
from app.models.system import Alert
from app.services.platform import capture_slots, capture_source_settings
from app.services.platform.capture_loads import kind_of

log = logging.getLogger(__name__)

RUNS_OUT = "source_log_runs_out"
WARN, URGENT, FINE = 0.5, 0.2, 0.6  # share of the time that is left; the alert closes above FINE
MYSQL, MONGO = ("mysql", "mariadb", "mysql-binlog"), ("mongodb", "mongo")
DAY = 86400


class Kept(NamedTuple):
    seconds: Optional[int]  # None: without an end, or not known
    note: str = ""


def note(db: Session, source_id: UUID, read_until_ms: int, kept: Optional[int], text: Optional[str]) -> None:
    """The caller commits."""
    now = datetime.now(timezone.utc)
    values = {"read_until": min(datetime.fromtimestamp(read_until_ms / 1000, timezone.utc), now)}
    if kept is not None or text is not None:
        values.update(kept_seconds=kept, note=text, measured_at=now)
    db.execute(pg_insert(CaptureLog).values(source_id=source_id, **values).on_conflict_do_update(index_elements=["source_id"], set_=values))


def to_measure(db: Session) -> List[UUID]:
    found = db.query(CaptureLog.source_id).join(Source, Source.source_id == CaptureLog.source_id).filter(Source.is_deleted.is_(False))
    return [source_id for (source_id,) in found]


def measure(db: Session, source_id: UUID) -> None:
    source, row = db.get(Source, source_id), db.get(CaptureLog, source_id)
    if source is None or row is None:
        return
    if not capture_slots.is_wanted(db, source):
        _close(db, row, "Nobody follows the changes of this source")
        db.commit()
        return
    kind = kind_of(source).lower()
    ask = _of_mysql if kind in MYSQL else _of_mongodb if kind in MONGO else None
    if ask is not None:
        try:
            kept = ask(source)
        except Exception as exc:  # what was measured before still counts; the driver's text can hold the login
            log.warning("source %s: how long it keeps its log could not be asked: %s", source_id, type(exc).__name__)
            kept = None if row.measured_at else Kept(None, "It is not known how long the source keeps its log: it could not be asked, or its login may not read it.")
        if kept is not None:
            row.kept_seconds, row.note, row.measured_at = kept.seconds, kept.note, datetime.now(timezone.utc)
    _judge(db, source, row)
    db.commit()


def _of_mysql(source: Source) -> Kept:
    import pymysql

    from app.services.platform.sample_rows import _login
    from app.utils import db_tls

    with _login(source) as (host, port, password):
        conn = db_tls.mysql_connect(source.ssl_enabled, source.ssl_config, host=host, port=port, user=source.username, password=password,
                                    connect_timeout=10, read_timeout=15)
        try:
            with conn.cursor() as cur:
                cur.execute("SHOW GLOBAL VARIABLES WHERE Variable_name IN ('binlog_expire_logs_seconds', 'expire_logs_days', 'version')")
                found = {k.lower(): v for k, v in cur.fetchall()}
                try:
                    cur.execute("SELECT value FROM mysql.rds_configuration WHERE name = 'binlog retention hours'")
                    managed = cur.fetchone()
                except pymysql.Error:  # not Amazon RDS
                    managed = None
        finally:
            conn.close()
    return mysql_keeps(found, managed)


def mysql_keeps(found: dict, managed: Optional[tuple]) -> Kept:
    if managed is not None:
        return Kept(int(managed[0] or 0) * 3600, "To keep it longer: CALL mysql.rds_set_configuration('binlog retention hours', 168);")
    seconds = float(found.get("binlog_expire_logs_seconds") or 0) or float(found.get("expire_logs_days") or 0) * DAY
    if not seconds:
        return Kept(None, "The source does not delete its log by itself.")
    maria = "mariadb" in str(found.get("version", "")).lower()
    return Kept(int(seconds), "To keep it longer: SET GLOBAL expire_logs_days = 7; and the same in the settings of the server." if maria
                else "To keep it longer: SET PERSIST binlog_expire_logs_seconds = 604800;")


def _of_mongodb(source: Source) -> Kept:
    from app.services.platform.sample_rows import _login, _mongo_client

    with _login(source) as (host, port, password):
        with _mongo_client(source, host, port, password) as client:
            entries = client["local"]["oplog.rs"]
            size = client["local"].command("collStats", "oplog.rs", maxTimeMS=10_000)
            oldest = next(entries.find({}, {"ts": 1}).sort("$natural", 1).limit(1).max_time_ms(10_000), None)
    if oldest is None:
        return Kept(None, "It is not known how long the source keeps its log: its log is empty for this login.")
    if size.get("size", 0) < 0.9 * size.get("maxSize", 0):
        return Kept(None, "The log of the source is not full yet, so nothing was deleted from it.")
    return Kept(max(int(datetime.now(timezone.utc).timestamp()) - oldest["ts"].time, 0),
                "The log has a fixed size, so it covers less time when more is written. To keep it longer: "
                "db.adminCommand({replSetResizeOplog: 1, size: Double(<megabytes>)}) on every member.")


def left(row: CaptureLog) -> Optional[int]:
    """Seconds until something is deleted that was not read. Below zero: it may be gone."""
    if row.kept_seconds is None:
        return None
    return int(row.kept_seconds - (datetime.now(timezone.utc) - row.read_until).total_seconds())


def _judge(db: Session, source: Source, row: CaptureLog) -> None:
    seconds = left(row)
    if seconds is None:
        return _close(db, row, "The source does not delete its log by itself any more")
    share = seconds / row.kept_seconds if row.kept_seconds else 0
    alert = db.get(Alert, row.alert_id) if row.alert_id else None
    if share >= WARN:
        return _close(db, row, "There is enough time again") if share >= FINE else None
    if alert is not None and alert.resolved:  # by a person: it stays closed until the problem has ended
        return None
    active = db.query(Connection.connection_id).filter(
        Connection.source_id == source.source_id, Connection.is_deleted.is_(False)).order_by(Connection.status != "active", Connection.created_at.desc())
    running = active.filter(Connection.status == "active").first()
    if not row.kept_seconds:
        text = "The source deletes its log as soon as it can, so changes can be lost at any interruption."
    elif seconds <= 0:
        text = (f"The source keeps its log for {span(row.kept_seconds)}, and what was read ends {span(row.kept_seconds - seconds)} ago. "
                "Changes in between are probably deleted; then the tables have to be loaded again.")
    else:
        text = (f"In {span(seconds)} the source deletes changes that were not read yet. It keeps its log for {span(row.kept_seconds)}, "
                f"and what was read ends {span(row.kept_seconds - seconds)} ago.")
    reason = ("" if not row.kept_seconds else "No connection of this source is active: resume one, or delete them." if running is None
              else "Check that a worker runs, that the source is not stopped, and that it does not wait for a decision.")
    if alert is None:
        latest = active.first()
        alert = Alert(connection_id=latest[0] if latest else None, bank_id=source.bank_id, sub_tenant_id=source.sub_tenant_id, alert_type=RUNS_OUT, resolved=False)
        db.add(alert)
    alert.severity, alert.title = "critical" if share < URGENT else "warning", f"The log of {source.source_name} runs out"[:500]
    alert.message = "\n".join(p for p in (f"{text} {reason}".strip(), row.note) if p)
    alert.alert_context = {"source_id": str(source.source_id), "seconds_left": seconds, "kept_seconds": row.kept_seconds}
    db.flush()
    row.alert_id = alert.alert_id
    return None


def _close(db: Session, row: CaptureLog, remark: str) -> None:
    alert = db.get(Alert, row.alert_id) if row.alert_id else None
    if alert is not None and not alert.resolved:
        alert.resolved, alert.resolved_at, alert.resolution_notes = True, datetime.now(timezone.utc), remark
    row.alert_id = None


def span(seconds: float) -> str:
    """Roughly, in words."""
    minutes = max(int(timedelta(seconds=max(seconds, 0)).total_seconds() // 60), 0)
    for size, name in ((1440, "day"), (60, "hour")):
        if minutes >= 2 * size:
            return f"{minutes // size} {name}s"
    return f"{minutes} minute{'' if minutes == 1 else 's'}"


def describe(db: Session, source: Source) -> str:
    """How long a connection can wait before changes are lost, for the person who has to decide."""
    if capture_slots.is_postgres(source):
        held = max((s.held_bytes for s in db.query(CaptureSlot).filter(CaptureSlot.source_id == source.source_id) if s.held_bytes is not None), default=None)
        limit = capture_source_settings.of(db, source.source_id).slot_limit_bytes
        size = "" if held is None else f", {held / 1024 ** 2:.0f} MB at the last look" if held < capture_slots.GB else f", {held / capture_slots.GB:.1f} GB at the last look"
        text = f"The source keeps its log until it was read{size}. Its disk can fill up while nobody reads."
        return text + (f" At {limit / capture_slots.GB:.0f} GB the log is given up, and the tables are loaded again." if limit else "")
    row = db.get(CaptureLog, source.source_id)
    if row is None or (row.kept_seconds is None and not row.note):
        return "It is not known how long the source keeps its log."
    seconds = left(row)
    if seconds is None:
        return row.note
    if seconds <= 0:
        return "The source has probably deleted changes that were not read yet. Then the tables have to be loaded again."
    return f"The source keeps its log for {span(row.kept_seconds)}. In {span(seconds)} it deletes changes that were not read yet."
