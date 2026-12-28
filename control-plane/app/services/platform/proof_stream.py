"""How far the writers of a connection are, read from the stream that their changes come through.

Every message says in ``safe_pos`` up to which position of the source all changes were sent before
it. So once a writer is done with a message and all before it, the copy has everything up to there.
"""
from __future__ import annotations

import json
from typing import Any, Dict, NamedTuple, Optional, Tuple
from uuid import UUID

import redis
from sqlalchemy.orm import Session

from app.models.capture import ConnectorState
from app.models.connection import Connection, Stream
from app.models.monitoring import InitialLoadCheckpoint
from app.models.platform import PlatformJob
from app.models.source_destination import Destination, Source
from app.services.platform import connect_settings, privacy_proof
from app.services.platform.capture_loads import dest_needs_transform_worker, loaded_by_capture
from app.services.platform.connect_letters import STREAMS
from app.services.platform.privacy_tables import LAKE, POSTGRES
from app.services.platform.upkeep_dead_letters import _redis

LANES = {LAKE: ("fusion:sink:stream:", "fusion:sink:active_connections"), **STREAMS}
LOOK_BACK = 10  # messages. Only a few kinds have no position


class Mark(NamedTuple):
    epoch: int
    safe_pos: Any


def lane(dest: Destination) -> Tuple[str, str]:
    """The stream prefix and the set in which the writers find connections."""
    return LANES.get(privacy_proof.kind_of(dest), LANES["connect"])


def has_stream(dest: Destination) -> bool:
    return privacy_proof.kind_of(dest) != POSTGRES or dest_needs_transform_worker(POSTGRES, (dest.connection_config or {}).get("snapshot_mode"))


def order(entry: str) -> Tuple[int, int]:
    ms, _, seq = str(entry).partition("-")
    return int(ms), int(seq or 0)


def _mark(fields: Dict[str, str]) -> Optional[Mark]:
    try:
        task = json.loads(fields.get("task") or "")
    except ValueError:
        return None
    if not isinstance(task, dict) or not task.get("epoch") or not task.get("safe_pos") or not any(task["safe_pos"]):
        return None
    return Mark(int(task["epoch"]), task["safe_pos"])


def _newest(client: redis.Redis, key: str, until: str) -> Optional[Mark]:
    for _ in range(LOOK_BACK):
        page = client.xrevrange(key, max=until, count=1)  # one by one: a message can be large
        if not page:
            return None
        entry, fields = page[0]
        if (found := _mark(fields)) is not None:
            return found
        until = f"({entry}"
    return None


def _groups(client: redis.Redis, key: str) -> list:
    """(last message given to a writer, oldest one it is not done with) of every group of writers."""
    try:
        groups = client.xinfo_groups(key)
    except redis.ResponseError:  # there is no such stream
        return []
    out = []
    for g in groups:
        pending = client.xpending(key, g["name"])
        out.append((g["last-delivered-id"], pending["min"] if pending["pending"] else None))
    return out


def handled(client: redis.Redis, key: str, entry: str) -> bool:
    groups = _groups(client, key)
    return bool(groups) and all(order(last) >= order(entry) and (oldest is None or order(oldest) > order(entry)) for last, oldest in groups)


def written(client: redis.Redis, key: str) -> Optional[Mark]:
    """What the newest message says that every writer is done with, like all before it."""
    until = None
    for last, oldest in _groups(client, key):
        at = (order(last), last) if oldest is None else (order(oldest), f"({oldest}")
        if until is None or at[0] < until[0] or at[0] == until[0] and at[1].startswith("("):
            until = at
    return _newest(client, key, until[1]) if until else None


def sink(client: redis.Redis, connection_id: Any) -> Optional[Mark]:
    """The lake writer deletes messages it is done with, and reports its position apart from them."""
    raw = client.get(f"fusion:sink:stats:{connection_id}")
    stats = json.loads(raw) if raw else {}
    return Mark(stats.get("epoch") or 0, stats["safe_pos"]) if stats.get("safe_pos") else None


def sent(client: redis.Redis, dest: Destination, connection_id: Any) -> Optional[Mark]:
    """What the source reader has sent so far."""
    return _newest(client, lane(dest)[0] + str(connection_id), "+") or (sink(client, connection_id) if privacy_proof.kind_of(dest) == LAKE else None)


def loading(db: Session, conn: Connection, stream: Stream) -> bool:
    if conn.initial_load_completed or not loaded_by_capture(conn):
        return False
    return db.query(InitialLoadCheckpoint.checkpoint_id).filter(
        InitialLoadCheckpoint.stream_id == stream.stream_id, InitialLoadCheckpoint.status == "completed").first() is None


def _reader(db: Session, source_id: UUID) -> Optional[Dict[str, Any]]:
    """What the connect service saved about a source it reads."""
    source = db.get(Source, source_id)
    if source is None or connect_settings.of(source.config) is None:
        return None
    saved = db.query(ConnectorState).filter(ConnectorState.source_id == source_id).populate_existing().first()
    return {"epoch": saved.epoch, "state": saved.state} if saved else None


def position(db: Session, job: PlatformJob, entry: Optional[str] = None) -> Dict[str, Any]:
    """How far the copy is. It also moves for tables without changes. ``handled``: whether the writers are done with a message."""
    conn, stream, dest = privacy_proof.stream_of(db, job)
    key = lane(dest)[0] + str(conn.connection_id)
    with _redis() as client:
        at = sink(client, conn.connection_id) if privacy_proof.kind_of(dest) == LAKE else written(client, key)
        done = handled(client, key, entry) if entry else None
    return {"epoch": at.epoch if at else 0, "safe_pos": at.safe_pos if at else None, "handled": done,
            "loading": loading(db, conn, stream), "reader": _reader(db, conn.source_id)}
