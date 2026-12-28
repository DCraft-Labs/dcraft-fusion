"""The fast lane of ``postgres_events.py``: many plain changes at once.

The next batches are read and prepared by other processes while one is being written, and rows go into
PostgreSQL with COPY. The lane takes only what it writes exactly like ``Delivery._batch``: rows without
transform steps, data contracts, erased people or changes that were set aside. For everything else it
steps aside. Nothing is acknowledged before its commit, and it always starts with what was read but not
acknowledged, so both ways can take over from each other at any batch, in the same order.

Batches are read before the lock of the connection is held, so another worker may have written them, and newer
ones, in the meantime. ``_still_ours`` finds that out under the lock; an old batch must never be written then.
"""
from __future__ import annotations

import logging
import os
import re
import time
import uuid
from collections import deque
from concurrent.futures import Future, ThreadPoolExecutor, wait
from dataclasses import dataclass, field
from typing import Any, Callable, Deque, Dict, List, Tuple

import psycopg2
import redis

from postgres_prepare import NOTHING_TO_DO, Done, Helpers, Part, shape_key
from postgres_reload import table_of

log = logging.getLogger("transform-worker.postgres-fast")

FROM_BYTES = int(os.getenv("POSTGRES_FAST_FROM_BYTES", "200000"))  # less than this is quicker without other processes
MOST_BYTES = 16 << 20  # of one transaction
MOST_MESSAGES = 100
AHEAD = 3  # batches that are read but not yet written
PIECE = 8  # messages for one helper
PAUSE = 10.0  # seconds without this lane after something that it cannot write
TURN = 30  # seconds after which another worker may go on with a connection when its worker has died
_KIND = re.compile(r'"type":\s*"(\w+)"')

helpers = Helpers()


class Turn:
    """Which worker looks after a connection. Two at once would be right, but slow: each would read and prepare what the other writes."""

    _OVER = "if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end"

    def __init__(self, r, connection_id: str):
        self.r, self.key, self.me = r, f"fusion:transforms:turn:{connection_id}", uuid.uuid4().hex

    def mine(self) -> bool:
        if self.r.set(self.key, self.me, nx=True, ex=TURN):
            return True
        return self.r.get(self.key) == self.me and bool(self.r.expire(self.key, TURN))

    def over(self) -> None:
        try:
            self.r.eval(self._OVER, 1, self.key, self.me)
        except redis.RedisError:
            pass  # it ends by itself


class StepAside(Exception):
    """The slower way has to write this batch. ``pause``: and what follows for a while."""

    def __init__(self, pause: bool = True):
        self.pause = pause


@dataclass
class Batch:
    texts: List[str] = field(default_factory=list)
    ids: List[str] = field(default_factory=list)
    bytes: int = 0
    noted: bool = False  # whether the helpers also give the hashes of the keys
    work: List[Any] = field(default_factory=list)


def _plain(text: str) -> bool:
    """A guess from the ends of the message, which hold everything but its rows. The helper looks properly."""
    kind = _KIND.search(text[:1500]) or _KIND.search(text[-1500:])
    return bool(kind) and (kind.group(1) == "cdc_transform" or kind.group(1) in NOTHING_TO_DO)


class Fast:
    def __init__(self, delivery):
        self.d = delivery
        self.not_before = 0.0
        self._reader = ThreadPoolExecutor(1, thread_name_prefix="postgres-read")
        self._place, self._end = "0", False
        self._old_rows: Dict[str, Tuple[int, int]] = {}  # table: batches until COPY is tried again, and how many next time

    def run(self, should_stop: Callable[[], bool]) -> bool:
        """Writes until the stream is empty or something else is needed. False when it wrote nothing."""
        d = self.d
        if time.monotonic() < self.not_before:
            return False
        d.letters.look()
        d.contracts.look()
        if self._other_rules():
            return False
        d._claim_from_others()
        self._place, self._end = "0", False
        first = self._read()
        if first.bytes < FROM_BYTES:
            return False
        self._prepare(first)
        waiting: Deque["Future[Batch]"] = deque()
        batch, wrote = first, False
        try:
            while batch.ids and not should_stop() and d.turn.mine():
                while len(waiting) < AHEAD:
                    waiting.append(self._reader.submit(self._read_next))
                try:
                    changes = self._write(batch)
                except StepAside as why:
                    if why.pause:
                        self.not_before = time.monotonic() + PAUSE
                    return wrote
                except (psycopg2.DataError, psycopg2.IntegrityError, psycopg2.ProgrammingError, psycopg2.NotSupportedError) as exc:
                    log.info("connection %s: a batch is written row by row (%s)", d.id, type(exc).__name__)
                    self.not_before = time.monotonic() + PAUSE
                    return wrote
                d._acknowledge(batch.ids, changes)
                wrote = True
                d.contracts.look()
                batch = waiting.popleft().result()
            return wrote
        finally:
            self._end = True
            wait(waiting)  # nobody else may read this stream at the same time

    def _other_rules(self) -> bool:
        return self.d.letters.any or bool(self.d.contracts._tables)

    # ------------------------------------------------------------------ reading ahead
    def _read_next(self) -> Batch:
        """In a thread of its own. An empty batch is the end."""
        batch = Batch() if self._end else self._read()
        self._prepare(batch)
        return batch

    def _read(self) -> Batch:
        """What was read before but not finished comes first, then what is new."""
        from postgres_events import CONSUMER, CONSUMER_GROUP
        d, batch = self.d, Batch()
        while len(batch.ids) < MOST_MESSAGES and batch.bytes < MOST_BYTES:
            found = d.r.xreadgroup(CONSUMER_GROUP, CONSUMER, {d.stream: self._place}, count=20)
            entries = [e for _, es in found or [] for e in es]
            if not entries:
                if self._place == ">":
                    break
                self._place = ">"
                continue
            for entry_id, fields in entries:
                if not fields or not _plain(fields["task"]):
                    self._end = True  # it is handled alone, by the other way
                    return batch
                batch.ids.append(entry_id)
                batch.texts.append(fields["task"])
                batch.bytes += len(fields["task"])
            if self._place != ">":
                self._place = entries[-1][0]
        return batch

    def _prepare(self, batch: Batch) -> None:
        batch.noted = self.d.loads.running()
        shapes = self._shapes()
        batch.work = [helpers.submit(batch.texts[i:i + PIECE], shapes, batch.noted) for i in range(0, len(batch.texts), PIECE)]

    def _shapes(self) -> Dict[Tuple, Tuple[List[str], List[str]]]:
        """The tables that are known, for every version of their columns."""
        out = {}
        for (schema, name, keys), table in list(self.d.tables.items()):
            if table.unique:
                for schema_id, columns in list(self.d.schemas.items()):
                    wanted = self.d.columns_of(columns)
                    if wanted.keys() <= table.types.keys():
                        out[schema, name, schema_id, keys] = list(wanted), [table.types[c] for c in wanted]
        return out

    def _answers(self, batch: Batch) -> List[Done]:
        for _ in range(20):  # tables that the helpers did not know
            answers = [w.result() for w in batch.work]
            if None in answers:
                raise StepAside
            unknown = next((a.unknown for a in answers if a.unknown), None)
            if unknown is None:
                return answers
            self._meet(unknown)
            self._prepare(batch)
        raise StepAside

    def _meet(self, message: dict) -> None:
        """Makes or looks up a table, so that the helpers know its columns."""
        d = self.d
        with d.pg, d.pg.cursor() as cur:
            self._lock(cur)
            if not d.people.nobody(message):
                raise StepAside
            table = d._table(cur, message, d._wanted(message))
        if not table.unique:
            raise StepAside

    # ------------------------------------------------------------------ writing
    def _lock(self, cur) -> None:
        cur.execute("SELECT pg_advisory_xact_lock(hashtextextended(%s, 0))", (f"dcraft:{self.d.id}",))

    def _still_ours(self, batch: Batch) -> bool:
        """Every worker acknowledges a batch before it locks for the next one. So while nothing of this one is
        acknowledged, nothing newer has been written."""
        from postgres_events import CONSUMER, CONSUMER_GROUP
        d = self.d
        waiting = d.r.xpending_range(d.stream, CONSUMER_GROUP, batch.ids[0], batch.ids[-1], len(batch.ids), consumername=CONSUMER)
        return len(waiting) == len(batch.ids) and {p["message_id"] for p in waiting} == set(batch.ids)

    def _write(self, batch: Batch) -> int:
        answers, d = self._answers(batch), self.d
        tables: Dict[Tuple, List[Part]] = {}
        for done in answers:
            for part in done.parts:
                tables.setdefault(shape_key(part.message), []).append(part)
        if len({key[:2] for key in tables}) < len(tables):
            raise StepAside(pause=False)  # the columns of a table change within this batch
        with d.pg, d.pg.cursor() as cur:  # one transaction
            self._lock(cur)
            if not self._still_ours(batch):
                raise StepAside(pause=False)
            d.letters.look()
            if self._other_rules() or not all(d.people.nobody(parts[0].message) for parts in tables.values()):
                raise StepAside
            running = d.loads.running()
            self._leave_out_older(running, batch.noted, [p for parts in tables.values() for p in parts])
            cur.execute("SELECT set_config('work_mem', '64MB', true) WHERE pg_size_bytes(current_setting('work_mem')) < 67108864")
            for key, parts in tables.items():
                self._table(cur, key, parts, running)
        return sum(done.changes for done in answers)

    def _leave_out_older(self, running: bool, noted: bool, parts: List[Part]) -> None:
        """As ``Loads.changed_since_begin``: a loaded row does not replace one that changed since the load began."""
        loaded = [p for p in parts if p.message.get("snapshot")]
        if not running:
            if loaded:  # sent by a worker without snapshot_begin
                raise StepAside
            return
        loads = self.d.loads
        if not noted or loads.r.exists(loads.guard + ":emptied"):
            raise StepAside
        with loads.r.pipeline(transaction=False) as p:
            for part in parts:
                if not part.message.get("snapshot") and part.hashes:
                    p.sadd(loads.guard + ":tables", table_of(part.message))
                    p.sadd(f"{loads.guard}:keys:{table_of(part.message)}", *part.hashes)
            p.execute()
        for part in loaded:
            noted_keys = f"{loads.guard}:keys:{table_of(part.message)}"
            if not part.hashes or not loads.r.exists(noted_keys):
                continue
            changed = loads.r.smismember(noted_keys, part.hashes)
            rows = len(part.lines)
            part.lines = [x for x, seen in zip(part.lines, changed[:rows]) if not seen]
            part.gone = [x for x, seen in zip(part.gone, changed[rows:]) if not seen]

    def _table(self, cur, key: Tuple, parts: List[Part], running: bool) -> None:
        d, message = self.d, parts[0].message
        table, columns = d.tables[key[0], key[1], key[3]], list(d._wanted(message))
        side = d.loads.side_of(cur, message) if running else None
        left, step = self._old_rows.get(table.ref, (0, 1))
        if side is None and all(p.new for p in parts):
            if left > 0:
                self._old_rows[table.ref] = left - 1, step
            elif table.copy_new(cur, columns, b"".join(line for p in parts for line in p.lines)):
                self._old_rows.pop(table.ref, None)
                return
            else:  # the same rows again, for example after a restart, or a table that was full before
                self._old_rows[table.ref] = step, min(step * 2, 64)
        table.replace(cur, columns, [(b"".join(p.lines), b"".join(p.gone)) for p in parts], side)
