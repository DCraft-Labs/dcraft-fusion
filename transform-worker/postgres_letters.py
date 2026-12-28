"""Changes that a PostgreSQL destination refused: they wait until a person sends them again.

The keys in Redis are the same as those of the connect service, whose letters.go describes them:
    fusion:connect:dead:<connection>            stream: task, table, reason, entry, keys
    fusion:connect:waiting:<connection>:<table> hash: key to "<letter> <entry>"
Anything newer for a key takes it out of the hash, so an older value never replaces a newer row.
"""
from __future__ import annotations

import json
import logging
from typing import Callable, Iterable, List, Optional, Tuple

import redis

from postgres_table import Key, key_hash

log = logging.getLogger("transform-worker.postgres-letters")


def entry_order(entry: str) -> Tuple[int, int]:
    ms, _, n = entry.partition("-")
    return int(ms or 0), int(n or 0)


def ref(message: dict) -> str:
    return f"{message['dest_schema']}.{message['dest_table']}".lower()


class Letters:
    def __init__(self, r: redis.Redis, cp, connection_id: str):
        self.r, self.cp, self.id = r, cp, connection_id
        self.dead = f"fusion:connect:dead:{connection_id}"
        self.any = True

    def look(self) -> None:
        """Before every batch: another worker may have set something aside. Without letters nothing is noted."""
        self.any = self.r.exists(self.dead) == 1

    def _waiting(self, table: str) -> str:
        return f"fusion:connect:waiting:{self.id}:{table}"

    def add(self, message: dict, key: Key, reason: str, entry: str) -> None:
        """``message`` holds only the change of this key."""
        table, k = ref(message), key_hash(key)
        letter = self.r.xadd(self.dead, {"task": json.dumps(message), "table": table, "reason": reason, "entry": entry, "keys": json.dumps([k])})
        self.r.hset(self._waiting(table), k, f"{letter} {entry}")
        self.any = True
        log.error("connection %s: a change was set aside: %s", self.id, reason)
        self.cp.post("/lake/alerts", {
            "connection_id": self.id, "alert_type": "sink_dead_letter", "severity": "critical", "title": "Changes are set aside",
            "message": f"Some changes of {table} were not written to PostgreSQL. They wait in the dead letter queue until somebody sends them again or throws them away.",
            "context": {"count": 1}})

    def arrived(self, table: str, keys: Iterable[Key]) -> None:
        """Newer values came for these keys."""
        hashes = [key_hash(k) for k in keys] if self.any else []
        if hashes:
            self.r.hdel(self._waiting(table), *hashes)

    def all_arrived(self, table: str, since: Optional[str] = None) -> None:
        """The table was emptied, or loaded completely from the entry ``since`` on."""
        if not self.any:
            return
        if since is None:
            self.r.delete(self._waiting(table))
            return
        old = [k for k, v in self.r.hgetall(self._waiting(table)).items() if entry_order(v.partition(" ")[2]) < entry_order(since)]
        if old:
            self.r.hdel(self._waiting(table), *old)

    def again(self, ask: dict, write: Callable[[dict, str], None]) -> Callable[[], None]:
        """Writes a letter again, and returns what to do after the commit."""
        found = self.r.xrange(self.dead, ask["letter"], ask["letter"], count=1)
        if not found:
            return lambda: None  # it was sent or thrown away already
        letter, fields = found[0]
        message, keys = json.loads(fields["task"]), json.loads(fields.get("keys") or "[]")
        if message.get("format") != 2 or message.get("type") != "cdc_transform" or not (keys or ask.get("force")):
            log.warning("connection %s: the letter %s cannot be sent again", self.id, letter)
            return lambda: None
        table = fields["table"]
        if not ask.get("force"):
            mine = self._mine(table, letter, keys)
            message["events"] = [e for e, k in zip(message["events"], keys) if k in mine]
        if message["events"]:
            write(message, fields.get("entry") or "0-0")

        def after() -> None:
            if mine := self._mine(table, letter, keys):  # what was refused again waits in another letter
                self.r.hdel(self._waiting(table), *mine)
            self.r.xdel(self.dead, letter)
        return after

    def _mine(self, table: str, letter: str, keys: List[str]) -> List[str]:
        """The keys whose newest value is in this letter."""
        values = self.r.hmget(self._waiting(table), keys) if keys else []
        return [k for k, v in zip(keys, values) if v and v.partition(" ")[0] == letter]
