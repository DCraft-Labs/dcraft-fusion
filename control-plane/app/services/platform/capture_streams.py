"""Drops what a removed connection left in Redis.

Its reader gets no settings any more, so nobody empties its stream. A full stream makes the
worker wait and holds up every other connection of the source, and with
``CDC_E2E_CHECKPOINT`` the saved position of a MongoDB source stops at the first unread message.
A paused connection is left alone: its reader still empties the stream.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import List
from uuid import UUID

import redis
from sqlalchemy.orm import Session

from app.config import settings
from app.models.connection import Connection

log = logging.getLogger(__name__)

# (streams, set of connections with messages) of each reader; cdc-worker-rust/src/bridge/stream.rs
LANES = (
    ("fusion:sink:stream:", "fusion:sink:active_connections"),
    ("fusion:transforms:stream:", "fusion:transforms:active_connections"),
    ("fusion:connect:stream:", "fusion:connect:active_connections"),
)
GUARDS = ("fusion:transforms:guard:", "fusion:connect:guard:", "fusion:connect:waiting:")

# The workers keep routes for a minute, and put a connection back into its set at most once a minute.
WAIT = timedelta(seconds=150)


def _removed(db: Session, members: List[str]) -> List[str]:
    ids = []
    for member in members:
        try:
            ids.append(UUID(member))
        except ValueError:
            continue
    if not ids:
        return []
    found = db.query(Connection.connection_id).filter(
        Connection.connection_id.in_(ids), Connection.is_deleted.is_(True), Connection.deleted_at < datetime.now(timezone.utc) - WAIT)
    return [str(connection_id) for (connection_id,) in found]


def drop_removed(db: Session) -> None:
    with redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=10) as client:
        for prefix, active in LANES:
            for connection_id in _removed(db, sorted(client.smembers(active))):
                # Out of the set last: if this stops halfway, the next run finds it again.
                client.unlink(prefix + connection_id)
                for guard in GUARDS:
                    tables = client.scan_iter(match=f"{guard}{connection_id}:*", count=1000)
                    client.unlink(guard + connection_id, *tables)
                client.unlink(f"fusion:connect:dead:{connection_id}")  # rows of a customer that nobody can send again
                client.srem(active, connection_id)
                log.info("connection %s was removed: dropped its stream %s%s", connection_id, prefix, connection_id)
