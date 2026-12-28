"""Compares every active source with what was seen last time and records what changed."""
from __future__ import annotations

import asyncio
import logging
import time
from datetime import datetime, timedelta, timezone

from sqlalchemy import or_

from app.config import settings
from app.utils.single_run import only_one

log = logging.getLogger(__name__)

LOCK = "fusion:schema-watch"
STARTUP_DELAY_S = 60
TICK_S = 10
LOOK_AGAIN_S = 60  # a source is not asked more often, however often its tables change
AFTER_ERROR_S = 300
_failed: dict = {}  # source -> when it did not answer


def diff_discovery(old_cache: dict, new_cache: dict, renames=None) -> list:
    """
    Compare old vs new discovery caches and return a list of change dicts.
    Detects: new columns, removed columns, type changes, table additions/removals.
    renames: (schema, table) -> {old: new} of the columns that only have another name. The worker has
    recorded those already, so they are neither removed nor new here.
    """
    changes = []
    old_tables = {
        (s["schema_name"], t["table_name"]): t
        for s in old_cache.get("schemas", [])
        for t in s.get("tables", [])
    }
    new_tables = {
        (s["schema_name"], t["table_name"]): t
        for s in new_cache.get("schemas", [])
        for t in s.get("tables", [])
    }

    # New tables
    for key in new_tables:
        if key not in old_tables:
            changes.append({
                "schema_name": key[0], "table_name": key[1],
                "change_type": "table_added",
                "new_schema": {c["column_name"]: c["data_type"]
                               for c in new_tables[key].get("columns", [])},
                "schema_diff": {"added_table": f"{key[0]}.{key[1]}"},
                "is_breaking": False,
            })

    # Removed tables
    for key in old_tables:
        if key not in new_tables:
            changes.append({
                "schema_name": key[0], "table_name": key[1],
                "change_type": "table_removed",
                "old_schema": {c["column_name"]: c["data_type"]
                               for c in old_tables[key].get("columns", [])},
                "new_schema": {},
                "schema_diff": {"removed_table": f"{key[0]}.{key[1]}"},
                "is_breaking": True,
            })

    # Column-level changes in existing tables
    for key in old_tables:
        if key not in new_tables:
            continue
        old_cols = {c["column_name"]: c for c in old_tables[key].get("columns", [])}
        new_cols = {c["column_name"]: c for c in new_tables[key].get("columns", [])}
        for old_name, new_name in (renames or {}).get(key, {}).items():
            if old_name in old_cols and old_name not in new_cols and new_name in new_cols and new_name not in old_cols:
                old_cols[new_name] = {**old_cols.pop(old_name), "column_name": new_name}

        for col_name, col_def in new_cols.items():
            if col_name not in old_cols:
                changes.append({
                    "schema_name": key[0], "table_name": key[1],
                    "change_type": "column_added",
                    "old_schema": {k: v["data_type"] for k, v in old_cols.items()},
                    "new_schema": {k: v["data_type"] for k, v in new_cols.items()},
                    "schema_diff": {"added": [col_name]},
                    "is_breaking": False,
                })
            elif old_cols[col_name].get("data_type") != col_def.get("data_type"):
                changes.append({
                    "schema_name": key[0], "table_name": key[1],
                    "change_type": "type_changed",
                    "old_schema": {k: v["data_type"] for k, v in old_cols.items()},
                    "new_schema": {k: v["data_type"] for k, v in new_cols.items()},
                    "schema_diff": {
                        "column": col_name,
                        "old_type": old_cols[col_name].get("data_type"),
                        "new_type": col_def.get("data_type"),
                    },
                    "is_breaking": True,
                })

        for col_name in old_cols:
            if col_name not in new_cols:
                changes.append({
                    "schema_name": key[0], "table_name": key[1],
                    "change_type": "column_removed",
                    "old_schema": {k: v["data_type"] for k, v in old_cols.items()},
                    "new_schema": {k: v["data_type"] for k, v in new_cols.items()},
                    "schema_diff": {"removed": [col_name]},
                    "is_breaking": True,
                })

    return changes


def check_source(db, source) -> int:
    """Records the changes of one source and returns how many there were."""
    from app.api.sources import _decrypt_password, _discover_database_schemas
    from app.models.capture_choices import CaptureTableColumns
    from app.models.schema_evolution import SchemaChangeEvent
    from app.services.platform import capture_renames

    asked = datetime.now(timezone.utc)
    found = _discover_database_schemas(
        connector_type=source.connector_definition.connector_type, host=source.host, port=source.port,
        database_name=source.database_name, username=source.username,
        password=_decrypt_password(source.password_encrypted),
        ssl_enabled=source.ssl_enabled, ssl_config=source.ssl_config or {},
        ssh_config=source.ssh_config or {}, extra_config=source.config or {},
    )
    if not found.get("schemas"):
        # Discovery reports a failure as an empty list; that is not "every table was dropped".
        log.warning("Schema watch: nothing could be read from source %s", source.source_id)
        return 0
    before = source.discovery_cache or {}
    looks = db.query(CaptureTableColumns).filter(CaptureTableColumns.source_id == source.source_id).all()
    renames = {(row.schema_name, row.table_name): capture_renames.newest(row.renames, source.last_discovery_at) for row in looks}
    changes = diff_discovery(before, found, renames) if before.get("schemas") else []
    now = datetime.now(timezone.utc)
    for change in changes:
        if change["change_type"] == "column_added":
            change["schema_diff"]["not_copied_by"] = capture_renames.not_copied_by(
                db, source.source_id, change["schema_name"], change["table_name"], change["schema_diff"]["added"][0])
        db.add(SchemaChangeEvent(
            source_id=source.source_id, table_name=change["table_name"], schema_name=change["schema_name"],
            change_type=change["change_type"], old_schema=change.get("old_schema"),
            new_schema=change.get("new_schema", {}), schema_diff=change.get("schema_diff", {}),
            detected_at=now, detected_by="periodic-reintrospection", is_breaking=change["is_breaking"],
            impact_assessment={}, status="pending",
        ))
    source.discovery_cache = found
    source.last_discovery_at = now
    db.query(CaptureTableColumns).filter(CaptureTableColumns.source_id == source.source_id, CaptureTableColumns.look_wanted_at < asked).update(
        {"look_wanted_at": None}, synchronize_session=False)
    db.commit()
    return len(changes)


def check_due() -> None:
    """Checks the active sources whose last look is older than the configured interval, and those
    whose worker has just read a change of a table."""
    from app.database import SessionLocal
    from app.models.capture_choices import CaptureTableColumns
    from app.models.source_destination import Source

    db = SessionLocal()
    try:
        now = datetime.now(timezone.utc)
        cutoff = now - timedelta(hours=settings.SCHEMA_REINTROSPECT_INTERVAL_HOURS)
        wanted = db.query(CaptureTableColumns.source_id).filter(CaptureTableColumns.look_wanted_at.isnot(None))
        ids = [row[0] for row in db.query(Source.source_id).filter(
            Source.is_deleted.is_(False), Source.status == "active",
            or_(Source.last_discovery_at.is_(None), Source.last_discovery_at < cutoff,
                Source.source_id.in_(wanted) & (Source.last_discovery_at < now - timedelta(seconds=LOOK_AGAIN_S)))).all()]
        for source_id in ids:
            if time.monotonic() - _failed.get(source_id, float("-inf")) < AFTER_ERROR_S:
                continue
            _failed[source_id] = time.monotonic()
            try:
                source = db.get(Source, source_id)
                changed = check_source(db, source) if source else 0
                if source is None or source.last_discovery_at and source.last_discovery_at >= now:
                    _failed.pop(source_id, None)
                if changed:
                    log.info("Schema watch: %d change(s) on source %s", changed, source_id)
            except Exception:
                db.rollback()
                log.exception("Schema watch: source %s could not be checked", source_id)
    finally:
        db.close()


def check_alone() -> None:
    with only_one(LOCK) as mine:
        if mine:
            check_due()


class SchemaWatchService:
    async def run(self) -> None:
        await asyncio.sleep(STARTUP_DELAY_S)
        while True:
            try:
                await asyncio.get_running_loop().run_in_executor(None, check_alone)
            except asyncio.CancelledError:
                raise
            except Exception:
                log.exception("Schema watch failed")
            await asyncio.sleep(TICK_S)
