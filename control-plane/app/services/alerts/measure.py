"""What a rule can watch. None always means "could not be measured", never zero."""
from __future__ import annotations

import logging
from datetime import datetime, timezone
from typing import Callable, Dict, List, Optional

import redis
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.config import settings
from app.models.connection import Connection
from app.models.monitoring import InitialLoadCheckpoint, WorkerHeartbeat
from app.models.schema_evolution import SchemaChangeEvent
from app.models.source_destination import Source
from app.models.table_watch import TableCheck
from app.services.table_watch import judge, links_round, rounds, values_round

log = logging.getLogger(__name__)


def _minutes_since(moment: Optional[datetime]) -> Optional[float]:
    if moment is None:
        return None
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    return round(max(0.0, (datetime.now(timezone.utc) - moment).total_seconds() / 60), 1)


def _live(conn: Connection) -> dict:
    from app.api.connections import _compute_cdc_live_stats
    return _compute_cdc_live_stats(str(conn.connection_id))


def _lag_seconds(_db: Session, conn: Connection) -> Optional[float]:
    return _live(conn).get("lag_seconds")


def _changes_waiting(_db: Session, conn: Connection) -> Optional[float]:
    return _live(conn).get("lag_events")


def _events_per_second(_db: Session, conn: Connection) -> Optional[float]:
    per_hour = _live(conn).get("events_per_hour")
    return None if per_hour is None else round(per_hour / 3600, 2)


def _since_commit(_db: Session, conn: Connection) -> Optional[float]:
    at = _live(conn).get("last_commit_at")
    return _minutes_since(datetime.fromisoformat(at.replace("Z", "+00:00"))) if at else None


def _set_aside(_db: Session, conn: Connection) -> Optional[float]:
    try:
        client = redis.from_url(settings.REDIS_URL, socket_timeout=5)
        return float(sum(client.xlen(f"fusion:{writer}:dead:{conn.connection_id}") for writer in ("sink", "connect")))
    except redis.RedisError:
        log.exception("could not count the changes set aside for %s", conn.connection_id)
        return None


def _failed_tables(db: Session, conn: Connection) -> Optional[float]:
    if conn.initial_load_completed:
        return 0.0
    return float(db.query(func.count(func.distinct(InitialLoadCheckpoint.source_table))).filter(
        InitialLoadCheckpoint.connection_id == conn.connection_id,
        InitialLoadCheckpoint.status.in_(("failed", "error"))).scalar() or 0)


def _schema_changes(db: Session, conn: Connection) -> Optional[float]:
    return float(db.query(func.count(SchemaChangeEvent.event_id)).filter(
        SchemaChangeEvent.source_id == conn.source_id, SchemaChangeEvent.is_breaking.is_(True),
        SchemaChangeEvent.status == "pending").scalar() or 0)


def _worker_silence(db: Session, conn: Connection) -> Optional[float]:
    """Since the worker that reads this source, or any worker of its type, last reported."""
    from app.services.source_assignment import source_type_for_worker_id, statefulset_source_type
    source = db.get(Source, conn.source_id)
    if source is None:
        return None
    seen = dict(db.query(WorkerHeartbeat.worker_id, WorkerHeartbeat.last_heartbeat_at))
    assigned = (source.config or {}).get("assigned_worker_id")
    if assigned:
        return _minutes_since(seen.get(assigned))
    definition = source.connector_definition
    wanted = statefulset_source_type(definition.connector_type if definition else None)
    if wanted is None:
        return None  # read by the connect service, which does not report this way
    of_type = [at for worker, at in seen.items() if source_type_for_worker_id(worker) in (wanted, None)]
    # No worker has ever reported: then the source has waited since the connection was last changed.
    return _minutes_since(max(of_type, default=conn.updated_at))


def _tables(db: Session, conn: Connection) -> List[tuple]:
    """``(check, limits)`` of the tables that were looked at lately."""
    checks = db.query(TableCheck).filter(TableCheck.connection_id == conn.connection_id).order_by(TableCheck.source_table)
    found = rounds.recent(checks, datetime.now(timezone.utc))
    limits = rounds.limits_of(db, conn.connection_id) if found else {}
    return [(c, rounds.merge(limits.get(""), limits.get(c.source_table))) for c in found]


def behind(db: Session, conn: Connection) -> Optional[List[str]]:
    known = [(c, w) for c, w in _tables(db, conn) if c.fresh_problem is None or c.behind_since is not None]
    now = datetime.now(timezone.utc)
    return [f"{c.source_table}: a row of the source has been missing for {int((now - c.behind_since).total_seconds() // 60)} minutes "
            f"(limit {w.behind_minutes})" for c, w in known if judge.is_behind(c.behind_since, w.behind_minutes, now)] if known else None


def lost_rows(db: Session, conn: Connection) -> Optional[List[str]]:
    known = [(c, w) for c, w in _tables(db, conn) if c.row_count is not None and c.content_problem is None]
    return [f"{c.source_table}: {c.row_count:,} rows, {c.rows_before:,} within the last day (limit {w.drop_percent} %)"
            for c, w in known if judge.lost_rows(c.rows_before, c.row_count, w.drop_percent)] if known else None


def emptier(db: Session, conn: Connection) -> Optional[List[str]]:
    known = [(c, w) for c, w in _tables(db, conn) if c.row_count is not None and c.content_problem is None]
    return [f"{c.source_table}.{column}: {one['now']:g} % empty, usually {one['before']:g} % (limit {w.empty_points} points more)"
            for c, w in known for column, one in sorted(c.emptier.items())] if known else None


def bad_values(db: Session, conn: Connection) -> Optional[List[str]]:
    """Which columns hold values that seem wrong, without the values: an alert may go to many people."""
    known = [c for c, w in _tables(db, conn) if w.check_values and c.values_at is not None and c.values_problem is None]
    own = rounds.limits_of(db, conn.connection_id) if known else {}
    return [f"{c.source_table}.{f['column']}: {f['rows']} of {f['of']} rows looked at, {WRONG.get(f['kind'], f['kind'])}"
            for c in known for f in values_round.shown(c.value_findings, own.get(c.source_table)) if not f["normal"]] if known else None


WRONG = {"sentinel": "a number that stands for no value", "placeholder_date": "a date nobody meant", "number_text": "numbers kept as text",
         "empty_text": "empty texts", "spellings": "one thing written in several ways"}


def broken_links(db: Session, conn: Connection) -> Optional[List[str]]:
    """Links that rows break, of the tables whose links are looked at."""
    known = {c.source_table for c, w in _tables(db, conn) if w.check_links}
    return [links_round.words(link) for link in links_round.broken(db, conn.connection_id) if link.child_table in known] if known else None


def _count(which: Callable[[Session, Connection], Optional[List[str]]]) -> Callable[[Session, Connection], Optional[float]]:
    def count(db: Session, conn: Connection) -> Optional[float]:
        found = which(db, conn)
        return None if found is None else float(len(found))
    return count


METRICS: Dict[str, Callable[[Session, Connection], Optional[float]]] = {
    "replication_lag_seconds": _lag_seconds,
    "changes_waiting": _changes_waiting,
    "throughput_events_per_sec": _events_per_second,
    "minutes_since_last_commit": _since_commit,
    "dlq_size": _set_aside,
    "failed_first_load_tables": _failed_tables,
    "breaking_schema_changes": _schema_changes,
    "minutes_since_worker_reported": _worker_silence,
    "tables_behind": _count(behind),
    "tables_lost_rows": _count(lost_rows),
    "tables_emptier": _count(emptier),
    "tables_bad_values": _count(bad_values),
    "tables_broken_links": _count(broken_links),
}
# What the number stands for, a line for each.
DETAILS: Dict[str, Callable[[Session, Connection], Optional[List[str]]]] = {
    "tables_behind": behind, "tables_lost_rows": lost_rows, "tables_emptier": emptier, "tables_bad_values": bad_values,
    "tables_broken_links": broken_links}
MOST_DETAILS = 10

OPERATORS: Dict[str, Callable[[float, float], bool]] = {
    "gt": lambda a, b: a > b, "gte": lambda a, b: a >= b, "lt": lambda a, b: a < b,
    "lte": lambda a, b: a <= b, "eq": lambda a, b: a == b, "ne": lambda a, b: a != b,
}
SYMBOLS = {"gt": ">", "gte": ">=", "lt": "<", "lte": "<=", "eq": "=", "ne": "≠"}
LABELS = {
    "replication_lag_seconds": "Replication lag (seconds)",
    "changes_waiting": "Changes waiting to be written",
    "throughput_events_per_sec": "Changes per second",
    "minutes_since_last_commit": "Minutes since the last write",
    "dlq_size": "Changes set aside",
    "failed_first_load_tables": "Tables whose first load failed",
    "breaking_schema_changes": "Breaking schema changes to review",
    "minutes_since_worker_reported": "Minutes since the worker last reported",
    "tables_behind": "Tables behind their source",
    "tables_lost_rows": "Tables that lost many rows",
    "tables_emptier": "Columns with many more empty values",
    "tables_bad_values": "Columns with values that seem wrong",
    "tables_broken_links": "Links between tables that rows break",
}


def details(db: Session, metric: str, conn: Connection) -> str:
    lines = (DETAILS[metric](db, conn) or []) if metric in DETAILS else []
    more = [f"and {len(lines) - MOST_DETAILS} more"] if len(lines) > MOST_DETAILS else []
    return "\n".join(lines[:MOST_DETAILS] + more)


def value(db: Session, metric: str, conn: Connection) -> Optional[float]:
    found = METRICS[metric](db, conn)
    return None if found is None else float(found)
