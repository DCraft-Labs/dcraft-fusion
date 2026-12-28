"""First loads and reloads of the tables that ``postgres_events.py`` writes.

Between ``snapshot_begin`` and ``snapshot_complete`` two things are noted:

* in Redis, the keys of live changes. Loaded rows with such a key are left out: they are older.
* in the destination, during a reload, the keys of all rows that arrive. At the end the rows
  without an entry there are the ones the source does not have any more, and are removed.

The second list is a table next to the real one, and every key is stored in the transaction of
its row. The state in Redis is always written after the commit, or it could promise more than
the destination holds. ``snapshot_begin`` and ``snapshot_complete`` are handled alone, after
everything before them was acknowledged, so after a crash only one of them can come again.

    fusion:transforms:guard:<connection>           set while a load runs
    fusion:transforms:guard:<connection>:epochs    hash: table to its load
    fusion:transforms:guard:<connection>:reloads   hash: table to {source, keys, keep, at}
    fusion:transforms:guard:<connection>:emptied   hash: table to the place in the log where the source emptied it
    fusion:transforms:guard:<connection>:drop      key tables of a finished reload that are still to be dropped
    fusion:transforms:guard:<connection>:keys:...  set: changed keys of a table
"""
from __future__ import annotations

import hashlib
import json
import logging
from typing import Callable, Dict, List, Optional, Set

import psycopg2
import redis
from psycopg2 import sql
from psycopg2.extras import execute_values

from postgres_letters import Letters, entry_order, key_hash
from postgres_table import Key, Table

log = logging.getLogger("transform-worker.postgres-reload")

GUARD_PREFIX = "fusion:transforms:guard:"
SWITCHED_OFF = "the table was switched off before its reload had finished"
LOST = "messages were lost before they were written"
Later = Callable[[], None]


def side_table(name: str) -> str:
    """The table with the keys of a reload. PostgreSQL cuts names after 63 bytes."""
    full = "_cdc_reload_" + name
    if len(full.encode()) <= 63:
        return full
    return full.encode()[:52].decode(errors="ignore") + "_" + hashlib.sha256(name.encode()).hexdigest()[:10]


def table_of(message: dict) -> str:
    return f"{message['dest_schema']}.{message['dest_table']}"


def source_of(message: dict) -> List[str]:
    return [message.get("source_schema") or "", message.get("source_table") or ""]


class Loads:
    """What is known about the running loads of one connection."""

    def __init__(self, r: redis.Redis, cp, connection_id: str, letters: Letters):
        self.r, self.cp, self.id, self.letters = r, cp, connection_id, letters
        self.guard = GUARD_PREFIX + connection_id
        self.reloads = self.guard + ":reloads"
        self._clear: Optional[Set[str]] = None

    # ------------------------------------------------------------------ changed keys
    def running(self) -> bool:
        return self.r.exists(self.guard) == 1

    def changed_since_begin(self, message: dict, keys: List[Key]) -> Set[Key]:
        """Notes the keys of live changes. For loaded rows it returns the keys that changed."""
        if message["snapshot"] and not self.running():
            self.r.set(self.guard, message["epoch"])  # sent by a worker without snapshot_begin
        if not keys or not self.running():
            return set()
        name = table_of(message)
        noted, hashes = f"{self.guard}:keys:{name}", [key_hash(k) for k in keys]
        if message["snapshot"]:
            return {k for k, seen in zip(keys, self.r.smismember(noted, hashes)) if seen}
        self.r.sadd(self.guard + ":tables", name)
        self.r.sadd(noted, *hashes)
        return set()

    # ------------------------------------------------------------------ emptied while it loads
    def _emptied(self, message: dict) -> List[int]:
        """Epoch and position, or nothing."""
        was = self.r.hget(self.guard + ":emptied", table_of(message)) if self.running() else None
        return json.loads(was) if was else []

    def since_emptied(self, message: dict) -> List[dict]:
        """The events of a message, without those from before the source emptied the table."""
        at = self._emptied(message)
        return [e for e in message["events"] if not at or not any(e.get("pos") or ()) or [message["epoch"], *e["pos"]] >= at]

    def empty(self, cur, table: Table, message: dict) -> Later:
        """Empties the table. Rows of a load that were read before can still arrive: the place is noted."""
        name, now = table_of(message), [message["epoch"], *(message.get("safe_pos") or (0, 0, 0))]
        if (at := self._emptied(message)) and at >= now:
            return lambda: None  # the same message again; newer rows are already there
        if any(t["shared"] and [t["source_schema"], t["source_table"]] == source_of(message)
               for t in self.cp.get(f"/connect/connections/{self.id}/tables")["tables"]):
            self.cp.post("/lake/alerts", {
                "connection_id": self.id, "alert_type": "connect_not_emptied", "severity": "warning",
                "title": "A table was emptied at the source, but not at the destination",
                "message": f"{name} also holds rows of another table, so nothing was removed from it. Give each source table a table of its own.",
                "context": {"count": 1}})
            return lambda: None
        table.truncate(cur)

        def after() -> None:
            self.letters.all_arrived(name.lower())
            if self.running():
                self.r.hset(self.guard + ":emptied", name, json.dumps(now))
        return after

    def _load(self, message: dict) -> str:
        # The capture worker can begin again in the same epoch, but then with another time. The
        # connect service always raises the epoch, and its time is only the clock.
        began = message.get("ts") or 0 if message.get("snapshot") else 0
        return f"{message['epoch']} {began}"

    def _is_new(self, message: dict) -> bool:
        """False when the same load is announced again."""
        was = self.r.hget(self.guard + ":epochs", table_of(message))
        if was is None:
            # An older version of this worker stored only the epoch, for the whole connection.
            old = not self.r.exists(self.guard + ":epochs") and self.r.get(self.guard) == str(message["epoch"])
            return not old
        (epoch, began), (old_epoch, old_began) = (map(int, x.split()) for x in (self._load(message), was))
        return epoch > old_epoch or (epoch == old_epoch and 0 not in (began, old_began) and began != old_began)

    def forget(self) -> None:
        self._clear = None
        names = self.r.smembers(self.guard + ":tables")
        self.r.delete(self.guard, self.guard + ":tables", self.guard + ":epochs", self.guard + ":emptied", self.reloads, *[f"{self.guard}:keys:{n}" for n in names])

    # ------------------------------------------------------------------ reload
    def begin(self, cur, message: dict, entry: str) -> Later:
        """Returns what to do after the commit."""
        name, new = table_of(message), self._is_new(message)
        old = self._state().get(name)
        state = None
        if message.get("reload") or (new or old) and self._left_by_the_older_writer(message):
            state = {"schema": message["dest_schema"], "table": message["dest_table"], "source": source_of(message), "keys": message["primary_keys"], "keep": "", "at": entry}
            if old and old["source"] != state["source"]:
                state, new = {**old, "keep": "more than one table is copied into it"}, False
            elif new:
                state["keep"] = self._make_side_table(cur, state)
            elif old:
                state = old
            else:
                state["keep"] = "this reload began before the version that can remove them was installed"

        def after() -> None:
            with self.r.pipeline(transaction=True) as p:
                if new:  # it is loaded from the start, so the loaded rows are newer than what was noted
                    p.delete(f"{self.guard}:keys:{name}")
                    p.hdel(self.guard + ":emptied", name)
                    p.hset(self.guard + ":epochs", name, self._load(message))
                p.set(self.guard, message["epoch"])
                if state:
                    p.hset(self.reloads, name, json.dumps(state))
                p.execute()
        return after

    def _left_by_the_older_writer(self, message: dict) -> bool:
        """The first load after a destination was moved here: its tables hold rows that are gone at the source."""
        if self._clear is None:
            self._clear = {f"{t['dest_schema']}.{t['dest_table']}" for t in self.cp.get(f"/connect/connections/{self.id}/tables")["tables"] if t.get("clear")}
        return table_of(message) in self._clear

    def _state(self) -> Dict[str, dict]:
        return {name: json.loads(raw) for name, raw in self.r.hgetall(self.reloads).items()}

    @staticmethod
    def _side(state: dict) -> sql.Identifier:
        return sql.Identifier(state["schema"], side_table(state["table"]))

    @staticmethod
    def _exists(cur, ident: sql.Identifier) -> bool:
        cur.execute("SELECT to_regclass(%s) IS NOT NULL", (ident.as_string(cur),))
        return cur.fetchone()[0]

    def _make_side_table(self, cur, state: dict) -> str:
        """Returns why it cannot be made. That is no reason to stop writing."""
        real, side = sql.Identifier(state["schema"], state["table"]), self._side(state)
        cur.execute("SAVEPOINT side")
        try:
            cur.execute(sql.SQL("DROP TABLE IF EXISTS {}").format(side))
            if self._exists(cur, real):  # otherwise there is nothing to remove
                keys = sql.SQL(", ").join(map(sql.Identifier, state["keys"]))
                cur.execute(sql.SQL("CREATE TABLE {} AS SELECT {} FROM {} WITH NO DATA").format(side, keys, real))
        except (psycopg2.ProgrammingError, psycopg2.NotSupportedError) as exc:
            cur.execute("ROLLBACK TO SAVEPOINT side")
            return f"the table {state['schema']}.{side_table(state['table'])} for the keys of the reload cannot be made: {exc.diag.message_primary}"
        cur.execute("RELEASE SAVEPOINT side")
        return ""

    def note(self, cur, table: Table, message: dict, keys: List[Key], letter_from: str = "") -> None:
        """Stores the keys of rows that arrive while their table is reloaded. ``letter_from``: the entry that a
        letter was made of. If that was before the reload, the source may not have its row any more."""
        side = self.side_of(cur, message, letter_from) if keys and self.running() else None
        if side is None:
            return
        names = [table.types[k] for k in table.keys]
        execute_values(cur, sql.SQL("INSERT INTO {} VALUES %s").format(side).as_string(cur), keys,
                       "(" + ", ".join(f"%s::{t}" for t in names) + ")", 1000)

    def side_of(self, cur, message: dict, letter_from: str = "") -> Optional[sql.Identifier]:
        """Where the keys of the rows that arrive are stored, if they have to be."""
        raw = self.r.hget(self.reloads, table_of(message))
        state = json.loads(raw) if raw else None
        if state is None or state["keep"] or (letter_from and entry_order(letter_from) < entry_order(state.get("at") or "")) \
                or not self._exists(cur, self._side(state)):
            return None
        return self._side(state)

    def keep(self, name: Optional[str], why: str) -> None:
        """A table missed rows, so its reload must remove nothing. ``None``: any of them may have."""
        for table, state in self._state().items():
            if name in (None, table) and not state["keep"]:
                self.r.hset(self.reloads, table, json.dumps({**state, "keep": why}))

    def end(self, cur, message: dict) -> Later:
        """Removes what did not come again. Returns what to do after the commit."""
        states = self._state()
        if not states:
            return lambda: (self.forget(), self._drop_sides(cur.connection))
        now = {(t["source_schema"], t["source_table"], f"{t['dest_schema']}.{t['dest_table']}"): t
               for t in self.cp.get(f"/connect/connections/{self.id}/tables")["tables"]}
        loaded = message.get("loaded")
        report, why = [], {}
        for name, state in sorted(states.items()):
            keep = state["keep"]
            if not keep:
                table = now.get((*state["source"], name))
                if loaded is not None and state["source"] not in [[t["schema"], t["table"]] for t in loaded] or not (table and table["enabled"]):
                    keep = SWITCHED_OFF
                elif table["shared"]:
                    keep = "something else is copied into it too"
            why[name] = keep
            removed = 0 if keep else self._sweep(cur, state)
            log.info("connection %s: the reload of %s is finished, %s rows removed%s", self.id, name, removed, f", others kept because {keep}" if keep else "")
            report.append({"table_ref": name.lower(), "removed": removed, "kept_because": keep[:1000]})

        def after() -> None:
            self.cp.post(f"/connect/connections/{self.id}/reloaded", {"tables": report})
            for name, state in states.items():
                if state["keep"] != LOST and why[name] != SWITCHED_OFF and state.get("at"):  # every row it still has was brought
                    self.letters.all_arrived(name.lower(), state["at"])
            self.r.set(self.guard + ":drop", json.dumps(list(states.values())))
            self.forget()
            self._drop_sides(cur.connection)
        return after

    def _drop_sides(self, connection) -> None:
        """The key tables of a finished reload. They are noted, because a worker can be killed between the two."""
        for state in json.loads(self.r.get(self.guard + ":drop") or "[]"):
            try:
                with connection as pg, pg.cursor() as cur:
                    cur.execute(sql.SQL("DROP TABLE IF EXISTS {}").format(self._side(state)))
            except psycopg2.ProgrammingError as exc:  # the name belongs to somebody else
                log.warning("connection %s: %s stays: %s", self.id, self._side(state).strings, exc.diag.message_primary)
        self.r.delete(self.guard + ":drop")

    def _sweep(self, cur, state: dict) -> int:
        """The number stays with the empty key table, so that it is not lost when this comes again after a crash."""
        real, side = sql.Identifier(state["schema"], state["table"]), self._side(state)
        if not self._exists(cur, side) or not self._exists(cur, real):
            return 0
        cur.execute("SELECT obj_description(to_regclass(%s), 'pg_class')", (side.as_string(cur),))
        done = cur.fetchone()[0]
        if done:
            return int(done)
        cur.execute(sql.SQL("ANALYZE {}").format(side))
        same = sql.SQL(" AND ").join(sql.SQL("w.{0} = t.{0}").format(sql.Identifier(k)) for k in state["keys"])
        cur.execute(sql.SQL("DELETE FROM {} AS t WHERE NOT EXISTS (SELECT 1 FROM {} AS w WHERE {})").format(real, side, same))
        removed = cur.rowcount
        cur.execute(sql.SQL("TRUNCATE TABLE {}").format(side))
        cur.execute(sql.SQL("COMMENT ON TABLE {} IS {}").format(side, sql.Literal(str(removed))))
        return removed
