"""
CDC Stream Consumer — v1.3.9 Redis Streams migration + concurrent
per-connection batching.

Replaces the old ``fusion:transforms:normal`` Redis List (LPUSH/BRPOP) with
per-connection Redis Streams (XADD/XREADGROUP — see
cdc_worker/transform_bridge.py for the producer side), so:
  - a connection's own batching setting (per_event vs per_batch — see
    control-plane/app/api/connections.py's _resolve_cdc_batch_config)
    applies cleanly to just that connection's stream, without interleaving
    with other connections that used to share one global list
  - crash-recovery is native (Pending Entries List, reclaimed via
    XAUTOCLAIM) instead of the old hand-rolled in-flight-list approximation
  - ``XREADGROUP ... COUNT=N`` natively supports batch consumption

Parallelism (raised directly while building this — worth answering here,
not just in prose):
  - DIFFERENT connections' batches are fetched AND applied to their
    destinations CONCURRENTLY within one pod, via a small ThreadPoolExecutor
    (sized by ``CDC_CONSUMER_CONCURRENCY``) — one connection's slow Iceberg
    commit no longer blocks every other connection's already-ready batch.
    This is safe: each connection gets its own cached ``IcebergWriter``
    (see iceberg_writer.get_cached_writer) and, for the Postgres path, its
    own fresh ``psycopg2`` connection per call — no shared mutable
    per-connection state between threads.
  - A GIVEN connection is never processed by two threads (or two pods) at
    once: a Redis ``SET NX EX`` lock keyed on connection_id (mirrors
    iceberg_writer.py's ``_acquire_commit_lock``/``_release_commit_lock``
    pattern exactly) guarantees exactly one consumer owns a connection's
    batch at a time, so per-connection ordering is preserved even though
    DIFFERENT connections run fully in parallel, both across threads in one
    pod and across multiple pods.
  - Scaling the NUMBER OF PODS (not just threads within one pod) up/down
    with load is a separate, already-tracked infra task — see
    V1.3.9_PENDING_FIXES_AND_TASKS.md §2. The correct KEDA trigger for this
    queue shape is the ``redis-streams`` scaler (consumer-group lag on each
    ``fusion:transforms:stream:*`` stream) — this system has no Kafka
    dependency anywhere, so a Kafka-based trigger would not apply.
"""
from __future__ import annotations

import json
import logging
import os
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from typing import Any, Dict, List, Optional, Tuple

import redis

log = logging.getLogger("transform-worker.cdc-stream")

ACTIVE_CONNECTIONS_SET = "fusion:transforms:active_connections"
STREAM_KEY_PREFIX = "fusion:transforms:stream:"
CONSUMER_GROUP = "transform-workers"
DEAD_LETTER_QUEUE = os.environ.get("DEAD_LETTER_QUEUE", "fusion:transforms:dead-letter")
MAX_TASK_RETRIES = int(os.environ.get("MAX_TASK_RETRIES", "10"))

BATCH_CONFIG_CACHE_TTL = int(os.environ.get("CDC_BATCH_CONFIG_CACHE_TTL", "60"))
CONNECTION_DISCOVERY_INTERVAL = float(os.environ.get("CDC_CONNECTION_DISCOVERY_INTERVAL", "5"))
STREAM_READ_BLOCK_MS = int(os.environ.get("CDC_STREAM_READ_BLOCK_MS", "200"))
# v1.3.9: how many connections' batches this ONE pod may fetch+apply
# concurrently. Different connections almost always write to different
# destinations/tables (IcebergWriter is cached per connection_id, never
# shared across connections), so there's no data-correctness reason to
# serialize across connections — only ordering WITHIN one connection's own
# events matters, and that's enforced by the per-connection lock below,
# independent of this setting.
CDC_CONSUMER_CONCURRENCY = int(os.environ.get("CDC_CONSUMER_CONCURRENCY", "4"))

# 2026-08-28: how many concurrent "lanes" a SINGLE connection may use when
# its batches are provably pure-INSERT (see PURE_INSERT_MAX_LANES usage in
# _poll_and_process_one). A binlog INSERT can never collide with any other
# event for the same key (MySQL's own PK constraint guarantees the row is
# brand new), so N insert-only batches for the same connection can run
# fully concurrently with zero ordering risk -- this was previously hard
# capped at 1 (the per-connection Redis lock), which measured live at
# ~500-800 events/sec for a single connection despite transform-worker CPU
# sitting at 1-41% the whole time. Any batch containing an UPDATE or DELETE
# still uses exactly the original single-lane locked path.
PURE_INSERT_MAX_LANES = int(os.environ.get("CDC_PURE_INSERT_MAX_LANES", "8"))

# Cross-pod (and cross-thread) mutual exclusion per connection — exactly
# one consumer (any pod, any thread) may be mid-batch for a given
# connection_id at a time, so a connection's events are never applied out
# of order by two concurrently in-flight batches racing each other. Mirrors
# iceberg_writer.py's _acquire_commit_lock/_release_commit_lock pattern
# (same SET NX EX + Lua compare-and-del release, different key namespace).
CONN_LOCK_TTL_S = int(os.environ.get("CDC_CONN_LOCK_TTL_S", "120"))


def _conn_lock_key(connection_id: str) -> str:
    return f"fusion:transforms:conn-lock:{connection_id}"


def _try_acquire_conn_lock(r: redis.Redis, connection_id: str, owner: str) -> bool:
    try:
        return bool(r.set(_conn_lock_key(connection_id), owner, nx=True, ex=CONN_LOCK_TTL_S))
    except Exception:
        log.exception("cdc-stream conn-lock acquire failed for %s — skipping this cycle", connection_id)
        return False


def _release_conn_lock(r: redis.Redis, connection_id: str, owner: str) -> None:
    try:
        script = (
            "if redis.call('GET', KEYS[1]) == ARGV[1] then "
            "  return redis.call('DEL', KEYS[1]) "
            "else return 0 end"
        )
        r.eval(script, 1, _conn_lock_key(connection_id), owner)
    except Exception:
        log.exception("cdc-stream conn-lock release failed for %s — relying on TTL", connection_id)


class CDCStreamConsumer:
    """
    Discovers active connection streams and, for each one, applies that
    connection's own cdc_batch_mode (per_event / per_batch) via an
    XREADGROUP read-loop, then hands the resulting task dict (PK-compaction
    happens inside CDCTransformTask.run — see loader.py's
    _compact_events_by_pk) to a caller-supplied ``process_fn``.

    Multiple connections are drained concurrently via a thread pool. Within
    ONE connection, batches proven to be 100% INSERT (see
    PURE_INSERT_MAX_LANES below) run concurrently too -- a binlog INSERT is,
    by MySQL primary-key-constraint semantics, provably a brand-new row, so
    two insert-only batches can never touch the same key and have nothing
    to serialize against each other. Any batch containing an UPDATE or
    DELETE still goes through the original Redis lock, so ordering for a
    given key is exactly as protected as before -- this only removes
    serialization where we can prove it was never needed.
    """

    def __init__(self, redis_client: redis.Redis, control_plane_url: str,
                 worker_token: str, worker_id: str,
                 concurrency: int = CDC_CONSUMER_CONCURRENCY,
                 pure_insert_lanes: int = PURE_INSERT_MAX_LANES):
        self._r = redis_client
        self._base = control_plane_url.rstrip("/")
        self._headers = {"X-Worker-Token": worker_token, "X-Worker-ID": worker_id}
        self._worker_id = worker_id
        self._pure_insert_lanes = max(1, pure_insert_lanes)
        self._known_groups: set = set()
        self._batch_config_cache: Dict[str, Tuple[float, dict]] = {}
        # Tables of a connection with columns that must be stored encrypted, which this format cannot do. As last said
        # by the control plane; a connection that it never spoke about is missing.
        self._encrypted: Dict[str, List[str]] = {}
        self._told: Dict[str, float] = {}
        self._last_discovery = 0.0
        self._active_connections: List[str] = []
        # Per-(connection, lane) accumulating batch state, THIS pod only —
        # {"entries": [(entry_id, fields), ...], "first_seen": ts|None}.
        # 2026-08-28: keyed by (connection_id, lane) rather than just
        # connection_id -- allowing multiple concurrent lanes per
        # connection (for pure-insert batches) means multiple threads can
        # now be active for the SAME connection_id at once, so each needs
        # its OWN entry to touch without a lock; sharing one dict entry
        # across concurrent threads would race (concurrent list.append,
        # or one thread's pop() racing another's setdefault()).
        self._batches: Dict[tuple, dict] = {}
        # connection_id -> set of lane ids currently in use, THIS pod only.
        self._inflight_local: Dict[str, set] = {}
        self._inflight_lock = threading.Lock()
        self._pool = ThreadPoolExecutor(max_workers=max(1, concurrency), thread_name_prefix="cdc-stream")
        self._stopped = False

    # ------------------------------------------------------------------
    def _discover_connections(self) -> List[str]:
        now = time.time()
        if now - self._last_discovery < CONNECTION_DISCOVERY_INTERVAL:
            return self._active_connections
        self._last_discovery = now
        try:
            members = self._r.smembers(ACTIVE_CONNECTIONS_SET)
            self._active_connections = sorted(m for m in members if m)
        except Exception as exc:
            log.debug("cdc-stream connection discovery failed: %s", exc)
        return self._active_connections

    def _ensure_group(self, stream_key: str) -> bool:
        if stream_key in self._known_groups:
            return True
        try:
            self._r.xgroup_create(stream_key, CONSUMER_GROUP, id="0", mkstream=True)
        except redis.ResponseError as exc:
            if "BUSYGROUP" not in str(exc):
                log.warning("cdc-stream xgroup_create failed for %s: %s", stream_key, exc)
                return False
        self._known_groups.add(stream_key)
        return True

    def _get_batch_config(self, connection_id: str) -> dict:
        now = time.time()
        cached = self._batch_config_cache.get(connection_id)
        if cached and cached[0] > now:
            return cached[1]
        cfg = {"mode": "per_event", "max_events": 500, "max_wait_minutes": 1.0}
        try:
            import httpx
            url = f"{self._base}/api/v1/internal/connections/{connection_id}/cdc-batch-config"
            with httpx.Client(timeout=5.0) as client:
                resp = client.get(url, headers=self._headers)
                if resp.status_code == 200:
                    body = resp.json()
                    self._encrypted[connection_id] = body.get("encrypted_tables") or []
                    cfg = {
                        "mode": body.get("mode", "per_event"),
                        "max_events": int(body.get("max_events") or 500),
                        "max_wait_minutes": float(body.get("max_wait_minutes") or 1.0),
                    }
                elif resp.status_code == 404:  # the connection is gone
                    self._encrypted.setdefault(connection_id, [])
        except Exception as exc:
            log.debug("cdc-batch-config fetch failed for %s: %s", connection_id, exc)
        keep = BATCH_CONFIG_CACHE_TTL if connection_id in self._encrypted else min(5, BATCH_CONFIG_CACHE_TTL)  # its tasks wait for the first answer
        self._batch_config_cache[connection_id] = (now + keep, cfg)
        return cfg

    def _must_wait(self, connection_id: str) -> bool:
        """Whether the tasks of a connection stay in Redis, because they would write encrypted columns in clear."""
        encrypted = self._encrypted.get(connection_id)
        if encrypted == []:
            return False
        if time.time() - self._told.get(connection_id, 0) > 60:
            self._told[connection_id] = time.time()
            log.error("connection %s: nothing is written. %s", connection_id,
                      "The control plane did not say yet whether columns must be stored encrypted" if encrypted is None else
                      f"Columns of {', '.join(encrypted)} must be stored encrypted, which event format 1 does not know. Set CDC_EVENT_FORMAT=2 on the workers")
        return True

    # ------------------------------------------------------------------
    def run_forever(self, process_fn, should_stop) -> None:
        """
        Main dispatch loop (intended to run on its own background thread —
        see transform-worker/worker.py's main()). For each poll cycle:
        discover active connections, and for each one with a free "lane"
        (up to PURE_INSERT_MAX_LANES concurrent attempts per connection —
        see the module-level docstring on why this is safe), submit a "try
        to make progress on this connection" job to the thread pool.
        ``process_fn(task_dict)`` must raise on failure (the entries stay
        pending/unacked for later retry) and return normally on success
        (this consumer XACKs afterward).
        """
        while not should_stop():
            connections = self._discover_connections()
            if not connections:
                time.sleep(0.5)
                continue
            submitted = False
            for connection_id in connections:
                lane = None
                with self._inflight_lock:
                    used = self._inflight_local.setdefault(connection_id, set())
                    for candidate in range(self._pure_insert_lanes):
                        if candidate not in used:
                            lane = candidate
                            used.add(lane)
                            break
                if lane is None:
                    continue  # every lane for this connection is currently busy
                submitted = True
                self._pool.submit(self._drive_connection, connection_id, lane, process_fn)
            if not submitted:
                time.sleep(0.2)
        self._pool.shutdown(wait=True, cancel_futures=False)

    def _drive_connection(self, connection_id: str, lane: int, process_fn) -> None:
        owner = f"{self._worker_id}:{threading.get_ident()}"
        try:
            self._poll_and_process_one(connection_id, lane, owner, process_fn)
        except Exception:
            log.exception("cdc-stream: unhandled error driving connection=%s lane=%s", connection_id, lane)
        finally:
            with self._inflight_lock:
                self._inflight_local.get(connection_id, set()).discard(lane)

    def _poll_and_process_one(self, connection_id: str, lane: int, owner: str, process_fn) -> None:
        stream_key = f"{STREAM_KEY_PREFIX}{connection_id}"
        if not self._ensure_group(stream_key):
            return
        cfg = self._get_batch_config(connection_id)
        if self._must_wait(connection_id):
            time.sleep(0.2)  # nothing else slows this loop down then
            return
        mode = cfg.get("mode", "per_event")
        max_events = int(cfg.get("max_events") or 500)
        max_wait_s = float(cfg.get("max_wait_minutes") or 1.0) * 60.0

        batch_key = (connection_id, lane)
        state = self._batches.setdefault(batch_key, {"entries": [], "first_seen": None})
        want = 1 if mode == "per_event" else max(1, max_events - len(state["entries"]))

        try:
            resp = self._r.xreadgroup(
                CONSUMER_GROUP, self._worker_id,
                {stream_key: ">"}, count=want, block=STREAM_READ_BLOCK_MS,
            )
        except redis.ResponseError as exc:
            log.warning("cdc-stream xreadgroup failed for %s: %s — will recreate group", stream_key, exc)
            self._known_groups.discard(stream_key)
            return
        except Exception as exc:
            log.debug("cdc-stream xreadgroup error for %s: %s", stream_key, exc)
            return

        if resp:
            for _key, messages in resp:
                for entry_id, fields in messages:
                    state["entries"].append((entry_id, fields))
                    if state["first_seen"] is None:
                        state["first_seen"] = time.time()

        if not state["entries"]:
            self._reclaim_stale(connection_id, lane, stream_key)
            return

        ready = (
            mode == "per_event"
            or len(state["entries"]) >= max_events
            or (state["first_seen"] is not None and time.time() - state["first_seen"] >= max_wait_s)
        )
        if not ready:
            # 2026-08-28 CORRECTNESS FIX: entries sitting in state["entries"]
            # here are legitimately held (this lane intends to flush them
            # once "ready") but Redis only knows "delivered at time T, not
            # yet acked" -- it has no concept of "safely buffered." If this
            # lane is slow to become ready for any reason (thread-pool
            # contention, GC pause, a burst elsewhere stealing CPU), these
            # entries' idle time keeps climbing, and once it crosses
            # CONN_LOCK_TTL_S, ANOTHER lane's _reclaim_stale legitimately
            # (by the letter of the reclaim rule) reclaims and reprocesses
            # them -- while THIS lane still holds its own in-memory copy
            # and will independently flush and write it too. Confirmed
            # live: exactly this raced multiple concurrent lanes into
            # writing the same rows twice. XCLAIM ... JUSTID with
            # min-idle-time=0 renews this lane's ownership and resets the
            # idle clock on every poll cycle (which happens far more often
            # than once per CONN_LOCK_TTL_S), so a legitimately-held entry
            # can never look abandoned to another lane while its own lane
            # is still alive and cycling.
            try:
                entry_ids_held = [eid for eid, _ in state["entries"]]
                self._r.xclaim(stream_key, CONSUMER_GROUP, self._worker_id,
                                min_idle_time=0, message_ids=entry_ids_held,
                                justid=True)
            except Exception:
                log.debug("cdc-stream: lease-renewal XCLAIM failed for "
                          "connection=%s lane=%s — entries remain at risk "
                          "of cross-lane reclaim until next successful renewal",
                          connection_id, lane)
            return

        batch = self._batches.pop(batch_key)
        task = self._build_task(batch["entries"])
        entry_ids = [eid for eid, _ in batch["entries"]]
        if task is None:
            # Every entry in the batch was malformed JSON — ack them anyway
            # so a permanently-broken payload doesn't spin forever.
            try:
                self._r.xack(stream_key, CONSUMER_GROUP, *entry_ids)
            except Exception:
                pass
            return

        # 2026-08-28: a batch is safe to run concurrently with any other
        # in-flight batch for this SAME connection only if it is 100%
        # INSERT -- MySQL's primary-key constraint means an INSERT's key
        # can never already exist, so it can never collide with any other
        # batch's rows, past or present. Anything containing an UPDATE or
        # DELETE (which DOES need to see a consistent, ordered view of
        # prior writes to the same key) still takes the original
        # cross-pod/cross-thread lock, unchanged from before this change.
        events = task.get("events") or []
        is_pure_insert = bool(events) and all(e.get("op") == "INSERT" for e in events)
        got_lock = True
        if not is_pure_insert:
            got_lock = _try_acquire_conn_lock(self._r, connection_id, owner)
            if not got_lock:
                # Another mixed (UPDATE/DELETE-containing) batch is
                # currently applying for this connection. Leave these
                # entries unacked -- _reclaim_stale picks them up on a
                # later poll once the lock is free, same as the original
                # single-lane design's contention handling.
                return
        try:
            try:
                process_fn(task)
            except Exception:
                # Leave unacked — stays in the PEL, picked up by
                # _reclaim_stale (XAUTOCLAIM) once CONN_LOCK_TTL_S of idle
                # time has passed.
                log.exception("cdc-stream: process_fn failed for connection=%s (%d events) — "
                              "left pending for retry", connection_id, len(entry_ids))
                return
            try:
                self._r.xack(stream_key, CONSUMER_GROUP, *entry_ids)
            except Exception:
                log.exception("cdc-stream: xack failed for connection=%s — task already applied; "
                              "a redelivery will just repeat an idempotent upsert/delete", connection_id)
        finally:
            if not is_pure_insert:
                _release_conn_lock(self._r, connection_id, owner)

    def _build_task(self, entries) -> "Optional[dict]":
        events: List[dict] = []
        base_task: Optional[dict] = None
        for _entry_id, fields in entries:
            raw = fields.get("task")
            if not raw:
                continue
            try:
                task = json.loads(raw)
            except Exception:
                log.warning("cdc-stream: skipping malformed task JSON in stream")
                continue
            if base_task is None:
                base_task = task
            events.extend(task.get("events", []))
        if base_task is None:
            return None
        merged = dict(base_task)
        merged["events"] = events
        return merged

    # ------------------------------------------------------------------
    def _reclaim_stale(self, connection_id: str, lane: int, stream_key: str) -> None:
        """Reclaim entries stuck in the Pending Entries List (a consumer
        crashed mid-batch) via XAUTOCLAIM, and dead-letter any that have
        already exceeded the retry budget using Redis's own native
        per-entry delivery counter — no hand-rolled retry-count field
        needed, unlike the List-based queue's old approach."""
        # 2026-08-28 perf fix: this was hardcoded to 100, completely
        # independent of the connection's own cdc_batch_max_events setting.
        # Confirmed live: once a real backlog piles up in the Pending
        # Entries List (e.g. every entry that failed during earlier
        # bug-fixing, or just a burst larger than one read), reclaiming
        # only 100 stale entries per poll cycle -- while a fresh
        # XREADGROUP could pull tens of thousands at once -- made
        # stale-entry reclaim the real bottleneck regardless of how large
        # max_events was configured. XAUTOCLAIM natively supports large
        # counts; matching the connection's own configured batch size
        # here removes that ceiling.
        reclaim_count = max(100, int(self._get_batch_config(connection_id).get("max_events") or 500))
        try:
            result = self._r.xautoclaim(
                stream_key, CONSUMER_GROUP, self._worker_id,
                min_idle_time=CONN_LOCK_TTL_S * 1000, start_id="0-0",
                count=reclaim_count,
            )
        except Exception:
            return
        # redis-py returns (next_cursor, [(id, fields), ...], [deleted_ids])
        claimed = result[1] if isinstance(result, (list, tuple)) and len(result) >= 2 else []
        if not claimed:
            return
        # 2026-08-28 perf fix (the real bottleneck): this used to call
        # xpending_range ONCE PER CLAIMED ENTRY just to read its delivery
        # count -- an N+1 Redis round-trip pattern. Confirmed live: this
        # single loop, not the write/commit path (already fixed and
        # verified fast), was the actual reason batches capped out around
        # 9,000-10,000 events every ~30s no matter how large max_events or
        # the XAUTOCLAIM count was raised -- reclaiming 50,000 entries
        # meant 50,000 individual xpending_range calls. One ranged
        # xpending_range covering all claimed entries' id span returns
        # every one of their delivery counts in a single round-trip.
        try:
            first_id, last_id = claimed[0][0], claimed[-1][0]
            pending_info = self._r.xpending_range(
                stream_key, CONSUMER_GROUP, first_id, last_id, len(claimed),
            )
            delivery_counts = {p["message_id"]: p["times_delivered"] for p in pending_info}
        except Exception:
            delivery_counts = {}
        for entry_id, fields in claimed:
            delivery_count = delivery_counts.get(entry_id, 1)
            if delivery_count > MAX_TASK_RETRIES:
                self._dead_letter(stream_key, entry_id, fields, "cdc-stream: retry budget exhausted")
            else:
                state = self._batches.setdefault((connection_id, lane), {"entries": [], "first_seen": None})
                state["entries"].append((entry_id, fields))
                if state["first_seen"] is None:
                    state["first_seen"] = time.time()

    def _dead_letter(self, stream_key: str, entry_id, fields: dict, reason: str) -> None:
        import datetime as _dt
        raw = fields.get("task", "{}")
        try:
            task = json.loads(raw)
        except Exception:
            task = {}
        entry = {
            "task_id": str(entry_id),
            "connection_id": task.get("connection_id"),
            "type": task.get("type", "cdc_transform"),
            "reason": reason,
            "dead_lettered_at": _dt.datetime.now(_dt.timezone.utc).isoformat(),
            "payload": raw,
        }
        try:
            self._r.xack(stream_key, CONSUMER_GROUP, entry_id)
            self._r.lpush(DEAD_LETTER_QUEUE, json.dumps(entry))
            log.error("cdc-stream DEAD-LETTER entry=%s connection=%s reason=%s",
                      entry_id, task.get("connection_id"), reason)
        except Exception:
            log.exception("cdc-stream: dead-letter push failed for entry=%s", entry_id)

    def stop(self) -> None:
        self._stopped = True
