"""Pieces of a first load that the transform worker of an older release gave up on: list them, drop them.

They wait in the Redis list ``fusion:transforms:dead-letter``. An entry's ``payload`` holds the
credentials of the source, and for a change also its rows: it never leaves this module.
"""
from __future__ import annotations

import json
from contextlib import contextmanager
from typing import Any, Dict, Iterator, List, Optional, Tuple

import redis

from app.config import settings

DEAD = "fusion:transforms:dead-letter"


class CannotRetry(Exception):
    """The text says why."""


@contextmanager
def connect() -> Iterator[redis.Redis]:
    client = redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=10)
    try:
        yield client
    finally:
        client.close()


def _entries(client: redis.Redis) -> Iterator[Tuple[str, Dict[str, Any]]]:
    for raw in client.lrange(DEAD, 0, -1):
        try:
            entry = json.loads(raw)
        except ValueError:
            continue
        if isinstance(entry, dict):
            yield raw, entry


def _task(entry: Dict[str, Any]) -> Dict[str, Any]:
    try:
        task = json.loads(entry.get("payload") or "")
    except ValueError:
        return {}
    return task if isinstance(task, dict) else {}


def _describe(entry: Dict[str, Any]) -> Dict[str, Any]:
    task = _task(entry)
    table = ".".join(filter(None, (task.get("source_schema"), task.get("source_table"))))
    return {"task_id": str(entry.get("task_id")), "table": table or None, "reason": str(entry.get("reason") or "")[:500],
            "at": entry.get("dead_lettered_at"), "can_retry": False}


def counts() -> Dict[str, int]:
    """By connection id."""
    out: Dict[str, int] = {}
    with connect() as client:
        for _, entry in _entries(client):
            connection_id = str(entry.get("connection_id"))
            out[connection_id] = out.get(connection_id, 0) + 1
    return out


def of_connection(connection_id: str) -> List[Dict[str, Any]]:
    with connect() as client:
        return [_describe(e) for _, e in _entries(client) if str(e.get("connection_id")) == connection_id]


def _find(client: redis.Redis, connection_id: str, task_id: str) -> Optional[Tuple[str, Dict[str, Any]]]:
    return next(((raw, e) for raw, e in _entries(client)
                 if str(e.get("connection_id")) == connection_id and str(e.get("task_id")) == task_id), None)


def retry(connection_id: str, task_id: str) -> bool:
    """Nobody runs these pieces any more. False: it is not in the list."""
    with connect() as client:
        if _find(client, connection_id, task_id) is None:
            return False
    raise CannotRetry("This piece is of an older release and cannot be tried again. Load the table again instead.")


def discard(connection_id: str, task_id: str) -> bool:
    with connect() as client:
        found = _find(client, connection_id, task_id)
        return found is not None and client.lrem(DEAD, 1, found[0]) > 0
