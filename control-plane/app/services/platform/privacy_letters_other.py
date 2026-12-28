"""Letters that other writers than the lake's set aside, for ``privacy_letters``.

- ``fusion:connect:dead:<connection>`` (warehouses, vector stores, PostgreSQL): a stream like the lake
  writer's. A letter holds a message with the changes concerned. Its ``keys`` stand for them in the hash
  ``fusion:connect:waiting:<connection>:<table>``, which says for each key which letter has its newest
  value. An older version kept one row whose values line up with a list of columns.
- ``fusion:transforms:dead-letter`` (first loads, and PostgreSQL destinations of an older version): one
  list for all customers. An entry wraps a message.
"""
from __future__ import annotations

import json
import time
from typing import Any, Dict, Iterable, List, Optional, Set, Tuple

from app.services.platform import privacy_spelling

CONNECT = "fusion:connect:dead:"
TRANSFORMS = "fusion:transforms:dead-letter"
PAGE = 50

# Changes an entry only if it is still there: a person may have sent it again in between.
_REPLACE = """
local at = redis.call('LPOS', KEYS[1], ARGV[1])
if not at then return 0 end
if #ARGV > 1 then redis.call('LSET', KEYS[1], at, ARGV[2]) else redis.call('LREM', KEYS[1], 1, ARGV[1]) end
return 1
"""


# Replaces a letter, and lets the hash of newest values point to the new one. Otherwise a letter that is sent
# again would leave out the rows of everybody else in it. ARGV: letter, number of keys that go, these keys,
# number of keys that stay, these keys, then the fields of the new letter, if there is one.
_REPLACE_KEYED = """
if redis.call('XDEL', KEYS[1], ARGV[1]) == 0 then return 0 end
local at, start = 2, #ARGV[1] + 1
local function own()
  local n, out = tonumber(ARGV[at]), {}
  for i = at + 1, at + n do
    local v = redis.call('HGET', KEYS[2], ARGV[i])
    if v and string.sub(v, 1, start) == ARGV[1] .. ' ' then out[#out + 1] = {ARGV[i], string.sub(v, start)} end
  end
  at = at + n + 1
  return out
end
for _, k in ipairs(own()) do redis.call('HDEL', KEYS[2], k[1]) end
local stay = own()
if at <= #ARGV then
  local id = redis.call('XADD', KEYS[1], '*', unpack(ARGV, at))
  for _, k in ipairs(stay) do redis.call('HSET', KEYS[2], k[1], id .. k[2]) end
end
return 1
"""


def replace_keyed(client: Any, stream: str, table: str, raw_keys: bytes, args: List[bytes], dropped: List[int]) -> bool:
    """``args``: the letter's id and the fields that stay, if any."""
    fields, keys = dict(zip(args[1::2], args[2::2])), json.loads(raw_keys)
    gone, stay = keys, []
    if fields:
        try:
            left = len(json.loads(fields[b"task"])["events"])
        except (ValueError, KeyError, TypeError):
            left = -1
        if len(keys) == left + len(dropped):  # else there is not one key for each change: only force sends it again
            gone, stay = [k for i, k in enumerate(keys) if i in dropped], [k for i, k in enumerate(keys) if i not in dropped]
        fields[b"keys"] = json.dumps(stay).encode()
    waiting = f"fusion:connect:waiting:{stream.rsplit(':', 1)[-1]}:{table}"
    return bool(client.eval(_REPLACE_KEYED, 2, stream, waiting, args[0], len(gone), *gone, len(stay), *stay,
                            *[x for pair in fields.items() for x in pair]))


def row_letter(message: Dict[str, Any]) -> bool:
    return isinstance(message.get("row"), dict) and isinstance(message.get("columns"), list)


def clean_row(message: Dict[str, Any], names: Iterable[Optional[str]], match) -> int:
    """How sure it is that this one row is about the person: 0 no, 1 yes, 2 the value is there, but its column is not known.

    ``names``: the person's column as it arrives and as it is stored, because the letter can hold either.
    """
    row, wanted = message["row"], {n.lower() for n in names if n}
    columns = [str(c.get("name", "")).lower() if isinstance(c, dict) else "" for c in message["columns"]]
    values = row.get("Values")
    if not isinstance(values, list) or len(values) != len(columns):
        return match(None)([row.get("Key"), values])
    at = [i for i, name in enumerate(columns) if name in wanted]
    if not at:
        return match(None)([row.get("Key"), values])
    kind = {i: privacy_spelling.KINDS.get(str(message["columns"][i].get("type", "")).lower(), "text") for i in at}
    return 1 if any(match("value", kind[i])({"value": values[i]}) for i in at) else 0


def sweep_list(client: Any, state: Dict[str, Any], own: Set[str], fields: Dict[str, Dict[str, Optional[str]]],
               person: str, clean, in_text, count, until: float) -> bool:
    """Goes from the oldest entry to the newest. New ones come in at the other end, so the place in ``state`` stays right."""
    while True:
        done = int(state.get("done", 0))
        page = client.lrange(TRANSFORMS, -(done + PAGE), -(done + 1))
        for raw in reversed(page):
            left = _clean_entry(raw, own, fields, person, clean, in_text)
            if left is not None:
                fresh, rows, sure, table, name = left
                if client.eval(_REPLACE, 1, TRANSFORMS, raw, *([fresh] if fresh is not None else [])):
                    count(fresh is None, rows, sure, table, name)
                if fresh is None:
                    continue
            state["done"] = int(state.get("done", 0)) + 1
            if time.monotonic() > until:
                return False
        if len(page) < PAGE:
            return True


def _clean_entry(raw: bytes, own: Set[str], fields: Dict[str, Dict[str, Optional[str]]], person: str,
                 clean, in_text) -> Optional[Tuple[Optional[bytes], int, bool, str, str]]:
    """None: nothing to do. Else (what stays, rows, sure, table, name of the entry)."""
    try:
        entry = json.loads(raw)
    except ValueError:
        return None  # nobody knows whose it is
    if not isinstance(entry, dict) or str(entry.get("connection_id")) not in own:
        return None
    payload = entry.get("payload")
    if not isinstance(payload, str):
        return None
    try:
        message = json.loads(payload)
    except ValueError:
        message = {}
    if entry.get("type") == "initial_load" and isinstance(message, dict) and "events" not in message:
        return None  # which part of a table to load again: no rows
    message = message if isinstance(message, dict) else {}
    table = f"{message.get('dest_schema') or ''}.{message.get('dest_table') or ''}".lower().strip(".")
    known = fields.get(str(entry["connection_id"]), fields[""])
    if table and table not in known:
        return None
    left, rows, sure = clean(payload, person, known.get(table))
    fresh = {**entry, "payload": left}
    if in_text(str(entry.get("reason") or ""), person):
        fresh["reason"] = "left out, because it named an erased person"
    if left is None:
        return (None, rows, sure, table, str(entry.get("task_id") or ""))
    if fresh == entry:
        return None
    return json.dumps(fresh).encode(), rows, sure, table, str(entry.get("task_id") or "")
