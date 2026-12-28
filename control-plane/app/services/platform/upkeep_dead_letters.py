"""Messages the lake writer (``cdc-sink-go``) could not use: list them, send them again, discard them.

They wait in the Redis stream ``fusion:sink:dead:<connection>``. Their ``task`` field holds
rows of the source: it never leaves this module. Sending one again only asks the writer to
do so, through the connection's own stream. The writer leaves out rows that changed again
since, and removes the message once the rest is in the lake.
"""
from __future__ import annotations

import json
from contextlib import contextmanager
from typing import Any, Dict, Iterator, List, NamedTuple, Optional
from uuid import UUID

import redis

from app.config import settings

PAGE = 50  # a message can be large
MOST = 20_000  # messages looked at in one call


class CannotReplay(Exception):
    """The text says why."""


class Letter(NamedTuple):
    id: str
    entry: str
    table: Optional[str]
    reason: str
    at: str
    comparable: bool  # the writer knows which of its rows changed again since


class Scan(NamedTuple):
    letters: List[Letter]
    total: int


@contextmanager
def _redis() -> Iterator[redis.Redis]:
    client = redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=10)
    try:
        yield client
    finally:
        client.close()


def _dead(connection_id: UUID) -> str:
    return f"fusion:sink:dead:{connection_id}"


def _order(stream_id: str) -> tuple:
    ms, _, seq = stream_id.partition("-")
    return int(ms or 0), int(seq or 0)


def _scan(client: redis.Redis, connection_id: UUID, table: Optional[str], reason: Optional[str]) -> Scan:
    key, state = _dead(connection_id), f"fusion:sink:guard:{connection_id}"
    lost = int(client.hget(state, "newer_lost") or 0)
    letters: List[Letter] = []
    start, seen = "-", 0
    while seen < MOST:
        page = client.xrange(key, min=start, count=PAGE)
        for letter_id, f in page:
            seen += 1
            ms, seq = _order(f.get("entry", ""))
            letter = Letter(letter_id, f.get("entry", ""), f.get("table") or None, f.get("reason", ""), f.get("at", ""),
                            f.get("ordered") == "1" and (ms << 20 | min(seq, (1 << 20) - 1)) > lost)
            if (table is None or letter.table == table) and (reason is None or letter.reason == reason):
                letters.append(letter)
        if len(page) < PAGE:
            break
        start = f"({page[-1][0]}"
    return Scan(letters, client.xlen(key))


def summary(connection_id: UUID) -> Dict[str, Any]:
    """Counts by table and reason."""
    with _redis() as client:
        found = _scan(client, connection_id, None, None)
    groups: Dict[tuple, Dict[str, Any]] = {}
    for letter in found.letters:
        g = groups.setdefault((letter.table, letter.reason), {
            "table_ref": letter.table, "reason": letter.reason, "count": 0, "needs_force": 0,
            "first_at": letter.at, "last_at": letter.at})
        g["count"] += 1
        g["needs_force"] += not letter.comparable
        g["last_at"] = letter.at
    return {"total": found.total, "complete": len(found.letters) >= found.total,
            "groups": sorted(groups.values(), key=lambda g: -g["count"])}


def replay(connection_id: UUID, table: Optional[str], reason: Optional[str], force: bool) -> Dict[str, int]:
    """Ask the writer to try messages again, oldest first. Asking twice does no harm."""
    with _redis() as client:
        stream = client.hget(f"fusion:sink:guard:{connection_id}", "stream")
        if not stream:
            raise CannotReplay("The lake writer has not served this connection since it learned to send messages again")
        found = _scan(client, connection_id, table, reason)
        chosen = sorted((x for x in found.letters if force or x.comparable), key=lambda x: _order(x.entry))
        for i in range(0, len(chosen), 500):
            with client.pipeline(transaction=True) as pipe:
                for letter in chosen[i:i + 500]:
                    pipe.xadd(stream, {"task": json.dumps({"type": "replay", "letter": letter.id, "force": force})})
                pipe.execute()
    return {"queued": len(chosen), "needs_force": len(found.letters) - len(chosen)}


def discard(connection_id: UUID, table: Optional[str], reason: Optional[str]) -> Dict[str, int]:
    """Delete messages for good. Their changes never reach the lake. ``left`` counts all that remain."""
    gone = 0
    with _redis() as client:
        ids = [x.id for x in _scan(client, connection_id, table, reason).letters]
        for i in range(0, len(ids), 500):
            gone += client.xdel(_dead(connection_id), *ids[i:i + 500])
        left = client.xlen(_dead(connection_id))
    return {"discarded": gone, "left": left}
