"""Changes that the connect service or the PostgreSQL writer set aside: list them, send them again, throw them away.

``platform-go/internal/connect/letters.go`` describes the keys in Redis. A letter's ``task`` holds
rows of the source: it never leaves this module. The writer sends a letter again itself, because
only it can do that between two changes. It leaves out rows that changed again since.
"""
from __future__ import annotations

import json
from typing import Any, Dict, List, NamedTuple, Optional
from uuid import UUID

import redis

from app.services.platform.upkeep_dead_letters import CannotReplay, _redis

PAGE = 50  # a letter can be large
MOST = 20_000  # letters looked at in one call
STREAMS = {"postgres": ("fusion:transforms:stream:", "fusion:transforms:active_connections"),
           "connect": ("fusion:connect:stream:", "fusion:connect:active_connections")}

# Takes the keys out of the list of newest values, but only where they still point to this letter.
_FORGET = """
for i = 2, #ARGV do
  local v = redis.call('HGET', KEYS[1], ARGV[i])
  if v and string.sub(v, 1, #ARGV[1] + 1) == ARGV[1] .. ' ' then redis.call('HDEL', KEYS[1], ARGV[i]) end
end
"""


class Letter(NamedTuple):
    id: str
    table: Optional[str]
    reason: str
    keys: List[str]
    rows: int
    usable: bool  # the writer understands it


def dead_key(connection_id: Any) -> str:
    return f"fusion:connect:dead:{connection_id}"


def _letter(letter_id: str, fields: Dict[str, str]) -> Letter:
    try:
        task = json.loads(fields.get("task") or "")
    except ValueError:
        task = None
    usable = isinstance(task, dict) and task.get("format") == 2 and task.get("type") == "cdc_transform"
    return Letter(letter_id, fields.get("table") or None, fields.get("reason", ""), json.loads(fields.get("keys") or "[]"),
                  len(task.get("events") or ()) if usable else 0, usable)


def _scan(client: redis.Redis, connection_id: UUID, table: Optional[str], reason: Optional[str], only: Optional[str] = None) -> List[Letter]:
    key, out, start, seen = dead_key(connection_id), [], only or "-", 0
    while seen < MOST:
        page = client.xrange(key, min=start, max=only or "+", count=PAGE)
        for letter in (_letter(i, f) for i, f in page):
            seen += 1
            if (table is None or letter.table == table) and (reason is None or letter.reason == reason):
                out.append(letter)
        if len(page) < PAGE:
            break
        start = f"({page[-1][0]}"
    return out


def _at(letter_id: str) -> str:
    from datetime import datetime, timezone
    return datetime.fromtimestamp(int(letter_id.partition("-")[0]) / 1000, timezone.utc).isoformat()


def summary(connection_id: UUID) -> Dict[str, Any]:
    """Counts by table and reason. ``not_usable`` letters can only be thrown away: load the table again."""
    with _redis() as client:
        letters, total = _scan(client, connection_id, None, None), client.xlen(dead_key(connection_id))
    groups: Dict[tuple, Dict[str, Any]] = {}
    for x in letters:
        g = groups.setdefault((x.table, x.reason), {"table_ref": x.table, "reason": x.reason, "count": 0, "needs_force": 0, "not_usable": 0,
                                                    "first_at": _at(x.id), "last_at": _at(x.id)})
        g["count"] += 1
        g["needs_force"] += x.usable and not x.keys
        g["not_usable"] += not x.usable
        g["last_at"] = _at(x.id)
    return {"total": total, "complete": len(letters) >= total, "groups": sorted(groups.values(), key=lambda g: -g["count"])}


def listed(connection_id: UUID, table: Optional[str], reason: Optional[str], after: Optional[str], limit: int) -> List[Dict[str, Any]]:
    """Single letters, oldest first. Never their rows."""
    with _redis() as client:
        out = [x for x in _scan(client, connection_id, table, reason) if after is None or _order(x.id) > _order(after)][:limit]
    return [{"id": x.id, "table_ref": x.table, "reason": x.reason, "at": _at(x.id), "rows": x.rows, "needs_force": x.usable and not x.keys,
             "usable": x.usable} for x in out]


def _order(letter_id: str) -> tuple:
    ms, _, seq = letter_id.partition("-")
    return int(ms), int(seq or 0)


def replay(connection_id: UUID, writer: str, table: Optional[str], reason: Optional[str], letter: Optional[str], force: bool) -> Dict[str, int]:
    """Asks the writer to send letters again, oldest first. Asking twice does no harm."""
    prefix, active = STREAMS[writer]
    with _redis() as client:
        found = _scan(client, connection_id, table, reason, letter)
        usable = [x for x in found if x.usable]
        if found and not usable:
            raise CannotReplay("An older version set these aside in a form that cannot be sent again. Load the table again instead")
        chosen = [x for x in usable if force or x.keys]
        for i in range(0, len(chosen), 500):
            with client.pipeline(transaction=True) as pipe:
                for x in chosen[i:i + 500]:
                    pipe.xadd(prefix + str(connection_id), {"task": json.dumps({"format": 2, "type": "replay", "letter": x.id, "force": force})})
                pipe.sadd(active, str(connection_id))
                pipe.execute()
    return {"queued": len(chosen), "needs_force": len(usable) - len(chosen)}


def discard(connection_id: UUID, table: Optional[str], reason: Optional[str], letter: Optional[str]) -> Dict[str, int]:
    """Throws letters away for good. ``left`` counts all that remain."""
    gone = 0
    with _redis() as client:
        for x in _scan(client, connection_id, table, reason, letter):
            if x.keys and x.table:
                client.eval(_FORGET, 1, f"fusion:connect:waiting:{connection_id}:{x.table}", x.id, *x.keys)
            gone += client.xdel(dead_key(connection_id), x.id)
        left = client.xlen(dead_key(connection_id))
    return {"discarded": gone, "left": left}
