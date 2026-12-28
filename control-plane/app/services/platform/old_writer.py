"""PostgreSQL destinations of releases before 2.0, and connections that nobody serves.

Those destinations were written by ``cdc_consumer.py``, which this release does not start: their
connections look active and copy nothing. ``move`` hands a destination to the present writer.
Its tables are then loaded again, so no change of the time in between is missing, and rows that
are gone at the source are removed (``connect_tables.tables``, "clear").
"""
from __future__ import annotations

import asyncio
import logging
import time
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional

import redis
from sqlalchemy.orm import Session, joinedload

from app import connectors
from app.config import settings
from app.models.connection import Connection, Stream
from app.models.monitoring import InitialLoadCheckpoint
from app.models.source_destination import Destination
from app.services.platform import connect_tables
from app.services.platform.capture_loads import dest_needs_transform_worker, loaded_by_capture
from app.utils.single_run import only_one

log = logging.getLogger(__name__)

NOT_SERVED = "connection_not_served"
OLD_GROUP = "fusion-spark"
SILENT_MS = 15 * 60_000  # a writer may be busy with one large batch for some minutes
OLD_SILENT_MS = 120_000  # it asks for changes every two seconds
EVERY_S = 300
STREAMS = {"lake": ("fusion:sink:stream:", "lake writer"), "postgres": ("fusion:transforms:stream:", "PostgreSQL writer (transform-worker)"),
           "connect": ("fusion:connect:stream:", "connector service")}


class CannotMove(ValueError):
    """The text is meant for the person who asked."""


def is_old(dest: Optional[Destination]) -> bool:
    if dest is None or connect_tables.kind_of(dest) not in connect_tables.POSTGRES:
        return False
    return not dest_needs_transform_worker("postgres", (dest.connection_config or {}).get("snapshot_mode"))


def _redis() -> redis.Redis:
    return redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=10)


def _old_streams(client: redis.Redis, source_id: Any) -> List[str]:
    return list(client.scan_iter(match=f"cdc:*:{source_id}:*", count=1000))


def _old_writer_runs(client: redis.Redis, source_id: Any) -> bool:
    for key in _old_streams(client, source_id):
        for group in client.xinfo_groups(key):
            if group["name"] == OLD_GROUP and any(c["idle"] < OLD_SILENT_MS for c in client.xinfo_consumers(key, OLD_GROUP)):
                return True
    return False


def connections_of(db: Session, dest: Destination) -> List[Connection]:
    return (db.query(Connection).options(joinedload(Connection.source), joinedload(Connection.destination))
            .filter(Connection.destination_id == dest.destination_id, Connection.is_deleted.is_(False)).order_by(Connection.connection_name).all())


def move(db: Session, dest: Destination) -> List[Connection]:
    """The caller commits. Returns the connections whose tables are loaded again."""
    db.refresh(dest, with_for_update=True)
    if not is_old(dest):
        raise CannotMove("This destination already uses the present writer")
    config = dict(dest.connection_config or {})
    if config.get("ssh_config"):
        raise CannotMove("The present writer cannot use an SSH tunnel. Make the database reachable without one and remove the tunnel first")
    connections = connections_of(db, dest)
    config.update(snapshot_mode="transform_worker", moved_at=datetime.now(timezone.utc).isoformat(), old_streams=True)
    dest.connection_config = config
    db.flush()
    for conn in connections:
        if not loaded_by_capture(conn):
            kind = conn.source.connector_definition.connector_name
            raise CannotMove(f"The tables of '{conn.connection_name}' cannot be loaded again: loading {kind} sources by the capture worker "
                             "is switched off (setting CAPTURE_FIRST_LOAD)")
    with _redis() as client:
        for conn in connections:
            if _old_writer_runs(client, conn.source_id):
                raise CannotMove("The older writer (cdc_consumer.py) still runs. Stop it first, or both write into the same tables")
    now, ids = datetime.now(timezone.utc), [c.connection_id for c in connections]
    for stream in db.query(Stream).filter(Stream.connection_id.in_(ids)):  # an empty name meant something else to the older writer
        stream.destination_schema_name = stream.destination_schema_name or config.get("schema_name") or "public"
    for conn in connections:
        if conn.status == "active":
            conn.initial_load_completed, conn.initial_load_completed_at, conn.initial_load_started_at = False, None, now
        connect_tables.alert(db, conn, NOT_SERVED, "", "", None)
    db.query(InitialLoadCheckpoint).filter(InitialLoadCheckpoint.connection_id.in_(ids)).delete(synchronize_session=False)
    return [c for c in connections if c.status == "active"]


# ---------------------------------------------------------------------- watching
def _entry_ms(entry_id: str) -> int:
    return int(entry_id.partition("-")[0])


def silent(client: redis.Redis, stream: str, now_ms: int) -> bool:
    """Whether messages have waited for a long time and nobody has asked for any since."""
    old = str(now_ms - SILENT_MS)
    if not client.exists(stream):
        return False
    groups = client.xinfo_groups(stream)
    if not groups:
        return bool(client.xrange(stream, max=old, count=1))
    for group in groups:
        unread = client.xrange(stream, min=f"({group['last-delivered-id']}", max=old, count=1) if _entry_ms(group["last-delivered-id"]) <= int(old) else []
        if not unread and not group["pending"]:
            continue
        if all(c["idle"] > SILENT_MS for c in client.xinfo_consumers(stream, group["name"])):
            return True
    return False


def _problem(client: redis.Redis, conn: Connection) -> Optional[str]:
    dest = conn.destination
    if is_old(dest):
        if _old_writer_runs(client, conn.source_id):
            return None
        return (f"The destination '{dest.destination_name}' was set up with a release before 2.0, whose writer is not part of this one. "
                "Nothing has been copied since the update. Open the destination and choose \"Move to the present writer\".")
    lane = "postgres" if connect_tables.kind_of(dest) in connect_tables.POSTGRES else \
        "connect" if connectors.find("destination", connect_tables.kind_of(dest)) else "lake"
    prefix, name = STREAMS[lane]
    if silent(client, prefix + str(conn.connection_id), int(time.time() * 1000)):
        return f"Changes wait, but the {name} has not asked for any for 15 minutes. Check that it runs; if it does, its log says why it stopped."
    return None


def watch(db: Session) -> None:
    """Raises an alert for every active connection that nobody serves, and ends it once somebody does."""
    active = (db.query(Connection).options(joinedload(Connection.destination).joinedload(Destination.connector_definition))
              .filter(Connection.is_deleted.is_(False), Connection.status == "active").all())
    with _redis() as client:
        for conn in active:
            if conn.destination is None:
                continue
            try:
                problem = _problem(client, conn)
            except redis.ResponseError as exc:  # the stream was just removed
                log.info("connection %s: %s", conn.connection_id, exc)
                continue
            connect_tables.alert(db, conn, NOT_SERVED, "critical", "Nothing copies the changes of this connection", problem)
        db.commit()
        _drop_old_streams(db, client)


def _drop_old_streams(db: Session, client: redis.Redis) -> None:
    """Changes that only the older writer could read. The capture worker notices the move within a minute."""
    for dest in db.query(Destination).filter(Destination.connection_config["old_streams"].astext == "true").all():
        config = dict(dest.connection_config)
        if (datetime.now(timezone.utc) - datetime.fromisoformat(config["moved_at"])).total_seconds() < 600:
            continue
        for conn in connections_of(db, dest):
            still = db.query(Connection).filter(Connection.source_id == conn.source_id, Connection.is_deleted.is_(False)).all()
            if not any(is_old(c.destination) for c in still) and (keys := _old_streams(client, conn.source_id)):
                client.unlink(*keys)
        config.pop("old_streams")
        dest.connection_config = config
        db.commit()


def run_once() -> None:
    from app.database import SessionLocal

    with only_one("fusion:not-served") as mine:
        if mine:
            with SessionLocal() as db:
                watch(db)


async def run() -> None:
    while True:
        await asyncio.sleep(EVERY_S)
        try:
            await asyncio.get_running_loop().run_in_executor(None, run_once)
        except Exception:
            log.exception("it could not be checked whether every connection is served")
