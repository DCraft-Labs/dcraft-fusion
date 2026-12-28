"""PostgreSQL destinations for event format 2 (contract/README.md).

One reader at a time per connection applies the messages in stream order, whole messages per
transaction, and acknowledges them after the commit. A transaction lock in the destination
keeps two workers apart. The same messages may be applied twice, with the same result.

``postgres_reload.py`` keeps newer live changes over loaded rows, and removes the rows that a
reload did not bring. ``snapshot_begin`` and ``snapshot_complete`` are therefore handled alone,
after everything before them was acknowledged.
"""
from __future__ import annotations

import hashlib
import json
import logging
import os
import tempfile
import threading
import time
import uuid
from concurrent.futures import ThreadPoolExecutor
from typing import Any, Callable, Dict, List, Optional, Tuple

import httpx
import psycopg2
import redis

import addresses
import postgres_preview
import tokens
from cdc_stream_consumer import (ACTIVE_CONNECTIONS_SET, CDC_CONSUMER_CONCURRENCY, CONNECTION_DISCOVERY_INTERVAL,
                                 CONSUMER_GROUP, STREAM_KEY_PREFIX, _release_conn_lock, _try_acquire_conn_lock)
from postgres_contracts import WAIT, Contracts, Held
from postgres_fast import Fast, Turn
from postgres_letters import Letters, ref
from postgres_people import ErasedPeople
from postgres_prepare import NOTHING_TO_DO
from postgres_reload import LOST, Later, Loads, table_of
from postgres_steps import Steps, StepsWrong, key_in
from postgres_table import NOT_WRITTEN, Key, Row, Table, pg_type, refusal

log = logging.getLogger("transform-worker.postgres-events")

MESSAGES_PER_BATCH = 20
CONSUMER = "postgres"  # always the same name, so a new worker finds what the last one left
ALONE = ("snapshot_begin", "snapshot_complete", "truncate", "replay")
REMOVED_WAIT = 120.0  # seconds; the control plane drops the stream of a removed connection soon


class Removed(Exception):
    """The connection was deleted while its last changes were still waiting. Nobody has to act."""


class ControlPlane:
    def __init__(self, base: str, token: str, worker_id: str):
        self._base = base.rstrip("/") + "/api/v1/internal"
        self._headers = {"X-Worker-Token": token, "X-Worker-ID": worker_id}

    def get(self, path: str) -> dict:
        response = httpx.get(self._base + path, headers=self._headers, timeout=15.0)
        response.raise_for_status()
        return response.json()

    def post(self, path: str, body: dict) -> None:
        httpx.post(self._base + path, json=body, headers=self._headers, timeout=15.0).raise_for_status()

    def ask(self, path: str, body: dict) -> dict:
        response = httpx.post(self._base + path, json=body, headers=self._headers, timeout=15.0)
        response.raise_for_status()
        return response.json()


def _reason(exc: Exception) -> str:
    """For people and logs, so without values of rows."""
    if isinstance(exc, psycopg2.Error):
        return refusal(exc)
    if isinstance(exc, httpx.HTTPStatusError):
        return f"the control plane answered {exc.response.status_code} to {exc.request.url.path}"
    return str(exc) if type(exc) in (RuntimeError, StepsWrong, addresses.Blocked) else type(exc).__name__


class Group:
    """Neighbouring rows of one table version. The last change of a key wins."""

    def __init__(self, message: dict):
        self.message = {k: v for k, v in message.items() if k != "events"}
        self.rows: Dict[Key, Optional[Row]] = {}  # None: deleted
        self.events: Dict[Key, Tuple[dict, str]] = {}  # with the entry it came in
        self.broken: Dict[Key, Tuple[Tuple[dict, str], str]] = {}  # newest changes that break the data contract, and why

    def takes(self, message: dict) -> bool:
        same = ("dest_schema", "dest_table", "schema_id", "primary_keys", "transform_steps")
        return all(self.message.get(k) == message.get(k) for k in same)


def key_of(event: dict, keys: List[str]) -> Key:
    return key_in(event["pk"], keys)


class Delivery:
    """Writes one connection."""

    def __init__(self, connection_id: str, r: redis.Redis, cp: ControlPlane, steps: Steps, old_format: Callable[[dict], None]):
        self.id = connection_id
        self.r, self.cp, self.steps, self.old_format = r, cp, steps, old_format
        self.token = tokens.Key(lambda: cp.ask("/access/tokens/key", {"connection_id": connection_id}))
        self.stream = STREAM_KEY_PREFIX + connection_id
        self.people = ErasedPeople(cp, connection_id)
        self.contracts = Contracts(cp, connection_id)
        self.letters = Letters(r, cp, connection_id)
        self.loads = Loads(r, cp, connection_id, self.letters)
        self.fast, self.turn = Fast(self), Turn(r, connection_id)
        self.pg = None
        self.other_type: Optional[str] = None
        self.schemas: Dict[int, dict] = {}
        self.tables: Dict[Tuple, Table] = {}
        self.group_made = False
        self.failures, self.not_before = 0, 0.0
        self.told_child = False
        self.counting, self.look_for_counting, self.aside = False, 0.0, 0  # aside: changes of this batch that became letters

    def close(self) -> None:
        self.turn.over()
        if self.pg is not None:
            self.pg.close()
        self.pg, self.other_type, self.tables = None, None, {}
        self.group_made = False  # the stream may be gone

    def run(self, should_stop: Callable[[], bool]) -> None:
        """Works until the stream is empty."""
        try:
            if self._connect() is not None:  # the older code for other destinations keeps nobody out
                self.people.look()
                self.contracts.look()
            while not should_stop() and self._has_work():
                if self.pg is not None and not self.turn.mine():
                    self.not_before = time.monotonic() + 1  # another worker is at it
                    return
                self._next(should_stop)
                self.failures = 0
                if self.pg is not None:
                    self.contracts.written()
                    self.contracts.look()
        except Held:  # the transaction was undone, and the entries stay unacknowledged
            self.failures, self.not_before = 0, time.monotonic() + WAIT
        except Exception as exc:
            self.close()
            if self._is_removed(exc):
                self.failures, self.not_before = 0, time.monotonic() + REMOVED_WAIT
                log.warning("connection %s: not written, because the connection was removed", self.id)
                return
            self.failures += 1
            wait = min(2 ** self.failures, 60)
            self.not_before = time.monotonic() + wait
            why = _reason(exc)
            log.error("connection %s: writing to PostgreSQL failed (%s: %s); trying the same changes again in %ss", self.id, type(exc).__name__, why, wait)
            if self.failures == 4 or isinstance(exc, StepsWrong) and self.failures == 1:
                self._tell("connect_write_failed", "critical", "Changes cannot be written to the destination", why)
        finally:
            self.turn.over()

    def _next(self, should_stop: Callable[[], bool] = lambda: False) -> None:
        """The fast lane, or one batch the way that can do everything."""
        if self._connect() is None or not self.fast.run(should_stop):
            self._batch()

    def _is_removed(self, exc: Exception) -> bool:
        """Any question about a connection that is gone gets 404. Only its settings say for certain that it is."""
        if isinstance(exc, Removed):
            return True
        if not isinstance(exc, httpx.HTTPStatusError) or exc.response.status_code != 404:
            return False
        try:
            self._settings()
        except Removed:
            return True
        except Exception:  # not known: it is told as the failure it was
            pass
        return False

    def _settings(self) -> Dict[str, Any]:
        try:
            return self.cp.get(f"/connections/{self.id}/destination-settings")["destination"]
        except httpx.HTTPStatusError as exc:
            if exc.response.status_code == 404:
                raise Removed from exc
            raise

    def _tell(self, kind: str, severity: str, title: str, why: str) -> None:
        try:
            self.cp.post("/lake/alerts", {"connection_id": self.id, "alert_type": kind, "severity": severity, "title": title, "message": why[:1500], "context": {"count": 1}})
        except Exception as exc:
            log.error("connection %s: the alert was not delivered (%s)", self.id, type(exc).__name__)

    def _has_work(self) -> bool:
        if not self.group_made:
            try:
                self.r.xgroup_create(self.stream, CONSUMER_GROUP, id="0", mkstream=True)
            except redis.ResponseError as exc:
                if "BUSYGROUP" not in str(exc):
                    raise
            self.group_made = True
        group = next(g for g in self.r.xinfo_groups(self.stream) if g["name"] == CONSUMER_GROUP)
        newest = self.r.xrevrange(self.stream, count=1)
        return bool(group["pending"]) or bool(newest and newest[0][0] != group["last-delivered-id"])

    def _connect(self):
        """``None`` for a destination that is not PostgreSQL."""
        if self.pg is None and self.other_type is None:
            settings = self._settings()
            if settings["connector_type"].lower() not in ("postgres", "postgresql"):
                self.other_type = settings["connector_type"]
            else:
                self.pg = psycopg2.connect(**connect_args(settings["connection_config"]))
        return self.pg

    def _old_message(self) -> None:
        """One message of format 1 for a destination that is not PostgreSQL."""
        owner = uuid.uuid4().hex
        if not _try_acquire_conn_lock(self.r, self.id, owner):
            time.sleep(1)  # another worker writes this connection
            return
        try:
            for entry_id, fields in self._read()[:1]:
                message = json.loads(fields["task"])
                if message.get("format") == 2:
                    raise RuntimeError(f"this worker writes event format 2 only to PostgreSQL, not to {self.other_type}")
                self._old(message)
                self.r.xack(self.stream, CONSUMER_GROUP, entry_id)
        finally:
            _release_conn_lock(self.r, self.id, owner)

    def _old(self, message: dict) -> None:
        """What is left of format 1 is written by the older code, which cannot encrypt."""
        encrypted = self.cp.get(f"/connections/{self.id}/cdc-batch-config").get("encrypted_tables")
        if encrypted:
            raise RuntimeError(f"changes from before CDC_EVENT_FORMAT=2 wait, because columns of {', '.join(encrypted)} must be stored encrypted")
        self.old_format(message)

    def _batch(self) -> None:
        pg = self._connect()
        if pg is None:
            self._old_message()
            return
        after: Optional[Later] = None
        self.aside = 0
        with pg, pg.cursor() as cur:  # one transaction
            cur.execute("SELECT pg_advisory_xact_lock(hashtextextended(%s, 0))", (f"dcraft:{self.id}",))
            self.letters.look()
            entries = self._without_lost(self._read())
            messages = [json.loads(fields["task"]) for _, fields in entries]
            alone = next((i for i, m in enumerate(messages) if m.get("format") != 2 or m["type"] in ALONE), None)
            if alone is not None:
                count = max(alone, 1)  # what is before it goes first
                entries, messages = entries[:count], messages[:count]
            if alone == 0:
                after = self._alone(cur, messages[0], entries[0][0])
            else:
                self._rows(cur, [(m, entry_id) for m, (entry_id, _) in zip(messages, entries)])
        if after:
            after()
        if entries:
            self._acknowledge([entry_id for entry_id, _ in entries], sum(len(m.get("events") or []) for m in messages) - self.aside)

    def _acknowledge(self, ids: List[str], changes: int) -> None:
        """As counting.go of the connect service: counted with the acknowledgement, and only while somebody wants it."""
        if time.monotonic() >= self.look_for_counting:
            self.counting, self.look_for_counting = bool(self.r.exists("fusion:usage:on")), time.monotonic() + 60
        if not self.counting or changes <= 0:
            self.r.xack(self.stream, CONSUMER_GROUP, *ids)
            return
        with self.r.pipeline() as both:
            both.xack(self.stream, CONSUMER_GROUP, *ids)
            both.hincrby(f"fusion:usage:{self.id}", time.strftime("%Y-%m-%d", time.gmtime()), changes)
            both.expire(f"fusion:usage:{self.id}", 40 * 86400)
            both.execute()

    def _read(self) -> List[Tuple[str, dict]]:
        self._claim_from_others()
        for start in ("0", ">"):  # first what was read before but not finished
            found = self.r.xreadgroup(CONSUMER_GROUP, CONSUMER, {self.stream: start}, count=MESSAGES_PER_BATCH)
            entries = [e for _, es in found or [] for e in es]
            if entries:
                return entries
        return []

    def _without_lost(self, entries: List[Tuple[str, dict]]) -> List[Tuple[str, dict]]:
        """Messages that Redis deleted before they were written cannot come back."""
        lost = [entry_id for entry_id, fields in entries if not fields]
        if lost:
            self.loads.keep(None, LOST)
            self.cp.post("/lake/alerts", {
                "connection_id": self.id, "alert_type": "connect_entries_lost", "severity": "critical",
                "title": "Changes were removed before they were written",
                "message": "Messages were deleted from the Redis stream before they were written to PostgreSQL, usually because the stream has a length limit. "
                           "Load the tables of this connection again.", "context": {"count": len(lost)}})
            self.r.xack(self.stream, CONSUMER_GROUP, *lost)
        return [e for e in entries if e[1]]

    def _claim_from_others(self) -> None:
        """Takes over what a worker of the old kind had read, before anything newer."""
        for other in self.r.xinfo_consumers(self.stream, CONSUMER_GROUP):
            if other["name"] != CONSUMER and other["pending"]:
                ids = [p["message_id"] for p in self.r.xpending_range(self.stream, CONSUMER_GROUP, "-", "+", 1000, consumername=other["name"])]
                self.r.xclaim(self.stream, CONSUMER_GROUP, CONSUMER, 0, ids, justid=True)

    # ------------------------------------------------------------------ messages
    def _alone(self, cur, message: dict, entry: str) -> Optional[Later]:
        """Returns what to do after the commit."""
        if message.get("format") != 2:
            self._old(message)
        elif message["type"] == "snapshot_begin":
            return self.loads.begin(cur, message, entry)
        elif message["type"] == "snapshot_complete":
            return self.loads.end(cur, message)
        elif message["type"] == "replay":
            return self.letters.again(message, lambda letter, came_from: self._letter(cur, letter, came_from))
        else:
            return self.loads.empty(cur, self._table(cur, message, self._wanted(message)), message)
        return None

    def _letter(self, cur, message: dict, came_from: str) -> None:
        """The changed keys were noted when it came the first time, and nothing newer was written since."""
        group = Group(message)
        for event in message["events"]:
            key = key_of(event, message["primary_keys"])
            group.rows[key], group.events[key] = None if event["op"] == "DELETE" else event["after"], (event, came_from)
        self._write(cur, group, came_from)

    def _rows(self, cur, messages: List[Tuple[dict, str]]) -> None:
        broken = self.contracts.check(messages)
        groups: List[Group] = []
        for message, entry in messages:
            if message["type"] in NOTHING_TO_DO:
                continue
            if message["type"] != "cdc_transform":
                raise RuntimeError(f"a message of the unknown type '{message['type']}'; this worker is older than the one that sent it")
            events, bad = {}, {}
            for event in self.loads.since_emptied(message):
                key = key_of(event, message["primary_keys"])
                if id(event) in broken:
                    bad[key] = event  # an older good change of this key is still written
                else:
                    events[key] = event
                    bad.pop(key, None)
            changed = self.loads.changed_since_begin(message, list({**events, **bad}))
            group = next((g for g in reversed(groups) if g.message["dest_table"] == message["dest_table"] and g.message["dest_schema"] == message["dest_schema"]), None)
            if group is None or not group.takes(message):
                group = Group(message)
                groups.append(group)
            for key, event in events.items():
                if key not in changed:
                    group.rows[key] = None if event["op"] == "DELETE" else event["after"]
                    group.events[key] = event, entry
                    group.broken.pop(key, None)
            for key, event in bad.items():
                if key not in changed:
                    group.broken[key] = (event, entry), broken[id(event)]
        for group in groups:
            self.letters.arrived(ref(group.message), [*group.rows, *group.broken])
            self._write(cur, group)
            self._broken_aside(cur, group)

    def _write(self, cur, group: Group, letter_from: str = "") -> None:
        wanted = self._wanted(group.message)
        # Before the steps, which may hide the person. Rows that are kept out become deletes.
        group.rows = self.people.keep_out(group.message, group.rows, wanted)
        rows = {k: r for k, r in group.rows.items() if r is not None}
        steps = group.message.get("transform_steps") or []
        refused: Dict[Key, str] = {}
        if not self.told_child and any(s.get("type") == "json_flatten_child" for s in steps):  # from before the API refused them
            self.told_child = True
            self._tell("transform_without_effect", "warning", "A child table is not written", "The transform step json_flatten_child has no effect: "
                       "PostgreSQL destinations do not get child tables. The table itself is written. Remove the step, or use json_flatten_inline.")
        if steps and rows:
            done = self.steps.run(steps, group.message["primary_keys"], rows, wanted, self.token.ready() if tokens.needed(steps) else None)
            rows, wanted, refused = done.rows, done.types or wanted, done.refused
        for row in rows.values():
            for name in row.keys() - wanted.keys():
                wanted[name] = "text"
        table = self._table(cur, group.message, wanted)
        for key, reason in refused.items():
            self._set_aside(group, key, f"{table.ref}: {NOT_WRITTEN}: {reason}")
        table.delete(cur, [k for k, r in group.rows.items() if r is None])
        table.upsert(cur, list(wanted), rows, lambda key, reason: self._set_aside(group, key, reason))
        self.loads.note(cur, table, group.message, list(rows), letter_from)

    def _broken_aside(self, cur, group: Group) -> None:
        if not group.broken:
            return
        left = Group(group.message)
        left.rows, left.events = {k: e["after"] for k, ((e, _), _why) in group.broken.items()}, {k: e for k, (e, _why) in group.broken.items()}
        kept = self.people.keep_out(group.message, dict(left.rows), self._wanted(group.message))
        for key, row in kept.items():
            if row is not None:
                self._set_aside(left, key, f"{ref(group.message)}: {NOT_WRITTEN}: {group.broken[key][1]}")
        left.rows = {k: None for k, row in kept.items() if row is None}
        if left.rows:  # they belong to an erased person now: they must go, not wait
            self._table(cur, group.message, self._wanted(group.message)).delete(cur, list(left.rows))

    def _wanted(self, message: dict) -> Dict[str, str]:
        schema_id = message["schema_id"]
        if schema_id not in self.schemas:
            self.schemas[schema_id] = self.cp.get(f"/table-schemas/{schema_id}")
        return self.columns_of(self.schemas[schema_id])

    @staticmethod
    def columns_of(schema: dict) -> Dict[str, str]:
        return {c["name"]: pg_type(c) for c in schema["columns"]}

    def _table(self, cur, message: dict, wanted: Dict[str, str]) -> Table:
        name = (message["dest_schema"], message["dest_table"], tuple(message["primary_keys"]))
        table = self.tables.get(name)
        if table is None or wanted.keys() - table.types.keys():
            table = self.tables[name] = Table(cur, message["dest_schema"], message["dest_table"], message["primary_keys"], wanted)
        return table

    def _set_aside(self, group: Group, key: Key, reason: str) -> None:
        if NOT_WRITTEN in reason:
            self.loads.keep(table_of(group.message), "some of its rows could not be written and were set aside")
        event, entry = group.events[key]
        self.aside += 1
        self.letters.add({**group.message, "events": [event]}, key, reason, entry)


def connect_args(config: Dict[str, Any]) -> Dict[str, Any]:
    if config.get("ssh_config"):
        raise RuntimeError("this worker cannot reach a PostgreSQL destination through an SSH tunnel")
    args = {**addresses.postgres(config.get("host"), config.get("port")), "user": config.get("username") or config.get("user"),
            "password": config.get("password"), "dbname": config.get("database_name") or config.get("database") or config.get("dbname"),
            "connect_timeout": 15, "keepalives_idle": 30, "application_name": "dcraft"}
    if config.get("ssl_enabled"):
        ssl = config.get("ssl_config") or {}
        args["sslmode"] = ssl.get("ssl_mode") or "require"
        for field, name in (("ssl_ca", "sslrootcert"), ("ssl_cert", "sslcert"), ("ssl_key", "sslkey")):
            if ssl.get(field):
                args[name] = _pem_file(ssl[field])
    return args


def _pem_file(text: str) -> str:
    """libpq reads certificates only from files. The same text always gets the same file."""
    folder = os.path.join(tempfile.gettempdir(), f"dcraft-pem-{os.getuid()}")
    os.makedirs(folder, mode=0o700, exist_ok=True)
    path = os.path.join(folder, hashlib.sha256(text.encode()).hexdigest())
    with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:
        f.write(text)
    return path


class PostgresEvents:
    """Finds the connections that have changes and writes several of them at the same time."""

    def __init__(self, redis_client: redis.Redis, control_plane_url: str, worker_token: str, worker_id: str, engine, old_format: Callable[[dict], None]):
        self._r = redis_client
        cp = ControlPlane(control_plane_url, worker_token, worker_id)
        steps = Steps(engine.STEP_HANDLERS)
        self._new = lambda connection_id: Delivery(connection_id, redis_client, cp, steps, old_format)
        self._handlers = engine.STEP_HANDLERS
        self._deliveries: Dict[str, Delivery] = {}
        self._pool = ThreadPoolExecutor(max_workers=max(1, CDC_CONSUMER_CONCURRENCY), thread_name_prefix="postgres-events")

    def run_forever(self, should_stop: Callable[[], bool]) -> None:
        threading.Thread(target=postgres_preview.serve, args=(self._r, self._handlers, should_stop), name="postgres-preview", daemon=True).start()
        running: Dict[str, Any] = {}
        active, looked = set(), 0.0
        while not should_stop():
            try:
                if time.monotonic() - looked >= CONNECTION_DISCOVERY_INTERVAL:
                    active, looked = self._r.smembers(ACTIVE_CONNECTIONS_SET), time.monotonic()
                    for gone in self._deliveries.keys() - active - {c for c, f in running.items() if not f.done()}:
                        self._deliveries.pop(gone).close()
            except redis.RedisError as exc:
                log.error("Redis does not answer (%s); trying again", exc)
            for connection_id in active:
                if connection_id not in self._deliveries:
                    self._deliveries[connection_id] = self._new(connection_id)
                delivery = self._deliveries[connection_id]
                if (connection_id not in running or running[connection_id].done()) and time.monotonic() >= delivery.not_before:
                    running[connection_id] = self._pool.submit(delivery.run, should_stop)
            time.sleep(0.3)
        self._pool.shutdown(wait=True)
