"""
CDC → Transform-Worker bridge.

Architectural note (the bug this fixes):
  - cdc-worker publishes CDC events to Redis STREAMS via XADD
    (keys like ``cdc:{bank}:{tenant}:{source}:{schema}:{table}``).
  - transform-worker consumes from Redis LISTS via BRPOP
    (``fusion:transforms:high`` / ``fusion:transforms:normal``).
  These are different Redis data structures and key namespaces, so before
  this bridge CDC events were never consumed and CDC never synced end-to-end.

This module closes that gap. For each CDC event the worker emits, it:
  1. Resolves the (source_id, schema, table) → active Connection/Destination/
     Stream routes via the control-plane internal endpoint
     ``GET /api/v1/internal/workers/{worker_id}/transform-route/...``.
  2. Builds a ``cdc_transform`` task (the shape transform-worker's
     ``CDCTransformTask`` expects) and XADDs it to a per-connection Redis
     Stream, ``fusion:transforms:stream:{connection_id}``.

The original XADD to the ``cdc:*`` stream is kept for metrics/observability
and for any consumer that still reads streams. The bridge is additive.

v1.3.9 — Redis Streams migration (queue keyed by connection_id, not a
single shared list):
  One physical source can feed multiple connections (different
  destinations/transform_steps — that's how routing/fan-out already
  works), and each connection has its OWN batching preference
  (``resource_limits.cdc_batch_mode`` — see
  ``control-plane/app/api/connections.py``'s ``_resolve_cdc_batch_config``).
  A single shared list can't cleanly apply "connection A batches by 500,
  connection B processes per-event" since both would be interleaved in the
  same queue. Splitting the work queue by connection_id also means one
  connection's backlog or failure no longer blocks another's, which the
  old single ``fusion:transforms:normal`` list never gave us. Streams also
  give native crash-recovery (Pending Entries List, reclaimable via
  XAUTOCLAIM/XPENDING) in place of the old hand-rolled in-flight-list
  approximation, and ``XREADGROUP ... COUNT=N`` natively supports the
  transform-worker's per-connection batch reads
  (see transform-worker/cdc_stream_consumer.py).

  The raw ``cdc:*`` stream above stays SOURCE-keyed and unchanged — it is
  still the real, active feed for the Postgres-inline/Spark-consumer path
  (spark-consumer/consumer/redis_source.py, cdc_consumer.py) and must not
  be touched by this connection-keyed redesign.

Route resolution is cached per (source, schema, table) for
``ROUTE_CACHE_TTL`` seconds to avoid hammering the control plane on every
event.
"""
from __future__ import annotations

import json
import logging
import time
from typing import Any, Dict, List, Optional
from urllib.parse import quote

import redis

from cdc_worker.event_envelope import CDCEvent

log = logging.getLogger(__name__)

# v1.3.9: per-connection Redis Stream the transform-worker's CDCStreamConsumer
# XREADGROUPs from (see transform-worker/cdc_stream_consumer.py). Replaces
# the old single shared ``fusion:transforms:normal`` list.
STREAM_KEY_PREFIX = "fusion:transforms:stream:"
# Registry set the consumer polls to discover which connection streams
# currently have (or recently had) traffic, instead of needing to know the
# full set of connection_ids up front. Membership is added on every publish;
# it's never actively removed here (a connection that's deleted just stops
# getting new entries — a stale member costs the consumer one empty
# XREADGROUP per poll cycle, which is cheap).
ACTIVE_CONNECTIONS_SET = "fusion:transforms:active_connections"
ROUTE_CACHE_TTL = 60  # seconds
ROUTE_RETRY_S = 10  # how long old routes are used before the control plane is asked again


class RouteLookupError(RuntimeError):
    """The routes of a table could not be read, so its events must not be passed over."""


class RoutesRefused(RouteLookupError):
    """The control plane answered, and said no: this worker must not go on as before."""


class TransformBridge:
    """Bridges CDCEvent → transform-worker ``cdc_transform`` tasks.

    Constructed once per worker. ``publish_event`` is called for every event
    after the stream XADD. A failure that would lose an event is raised, so
    the source stops and reads again from its saved position.
    """

    def __init__(
        self,
        control_plane_url: str,
        worker_token: str,
        worker_id: str,
        redis_client: redis.Redis,
        stream_key_prefix: str = STREAM_KEY_PREFIX,
        cache_ttl: int = ROUTE_CACHE_TTL,
        fallback=None,
    ) -> None:
        self._base = control_plane_url.rstrip("/")
        self._headers = {
            "X-Worker-Token": worker_token,
            "X-Worker-ID": worker_id,
        }
        self._worker_id = worker_id
        self._redis = redis_client
        self._stream_key_prefix = stream_key_prefix
        self._cache_ttl = cache_ttl
        # (source_id, schema, table) -> (expires_at, routes)
        self._route_cache: Dict[tuple, tuple[float, List[dict]]] = {}
        # connection_id -> expires_at. 2026-08-28 perf fix: publish_event
        # used to SADD this connection into ACTIVE_CONNECTIONS_SET on
        # EVERY single event -- a second synchronous Redis round-trip per
        # event, on top of the XADD, for a fact (this connection is
        # active) that almost never changes between consecutive events
        # from the same binlog stream. Confirmed live: cdc-worker sat at
        # ~500-650 events/sec with CPU nowhere near saturated (~18%),
        # consistent with per-event Redis round-trip latency being the
        # actual ceiling, not CPU. Re-SADDing once per TTL window instead
        # of once per event halves the Redis calls on the hot path.
        self._active_marked: Dict[str, float] = {}
        # 2026-08-28 perf fix (part 2, pipelining): publish_event() used to
        # XADD synchronously, one Redis round-trip per event -- with CPU
        # nowhere near saturated (~18%), this per-call network round-trip
        # was the real ceiling (confirmed live: cdc-worker sustained only
        # ~294 events/sec matching a single round-trip's latency budget).
        # publish_event() now just STAGES tasks here; the caller
        # (worker.py's _stream_source loop) calls flush() periodically and
        # only advances its LSN checkpoint AFTER flush() returns -- so the
        # existing guarantee (an event's effect is durable, in the stream
        # or the fallback DB, before we ever admit to having "processed"
        # its LSN) is unchanged, just batched instead of per-event.
        self._pending: List[tuple[str, dict, str]] = []
        # 2026-07-25 fix (Bug #21): a FallbackQueue instance (the same one
        # the worker already builds for RedisStreamPublisher) so an XADD
        # failure here durably persists the task instead of just logging and
        # dropping it -- see fallback_queue.py's enqueue_bridge_task/
        # drain_bridge_tasks for the full rationale. drain_bridge_tasks now
        # XADDs (not LPUSHes) back into the same per-connection stream key
        # stored alongside the task.
        self._fallback = fallback

    # ------------------------------------------------------------------
    def _stream_key(self, connection_id: str) -> str:
        return f"{self._stream_key_prefix}{connection_id}"

    def _resolve_routes(self, source_id: str, schema: str, table: str) -> List[dict]:
        key = (source_id, schema, table)
        now = time.time()
        cached = self._route_cache.get(key)
        if cached and cached[0] > now:
            return cached[1]
        try:
            routes = self._fetch_routes(source_id, schema, table)
        except RoutesRefused:
            self._route_cache.pop(key, None)  # an outage afterwards must not bring them back
            raise
        except RouteLookupError as exc:
            if not cached:
                raise
            log.warning("%s; using the routes read earlier", exc)
            self._route_cache[key] = (now + ROUTE_RETRY_S, cached[1])
            return cached[1]
        self._route_cache[key] = (now + self._cache_ttl, routes)
        return routes

    def _fetch_routes(self, source_id: str, schema: str, table: str) -> List[dict]:
        try:
            import httpx
            # A table can be called ../<other source>/public/orders. Such a name goes beside the path, not into it.
            odd = any("/" in name or name in (".", "..") for name in (schema, table))
            path = "_/_" if odd else f"{quote(schema, safe='')}/{quote(table, safe='')}"
            url = (
                f"{self._base}/api/v1/internal/workers/{self._worker_id}"
                f"/transform-route/{quote(str(source_id), safe='')}/{path}"
            )
            with httpx.Client(timeout=5.0) as client:
                resp = client.get(url, headers=self._headers, params={"schema": schema, "table": table} if odd else None)
                if resp.status_code == 404:
                    return []
                if resp.status_code == 409:
                    raise RoutesRefused(f"the control plane gives no routes for {source_id}/{schema}/{table}: {resp.text[:500]}")
                resp.raise_for_status()
                return resp.json() or []
        except RoutesRefused:
            raise
        except Exception as exc:
            raise RouteLookupError(
                f"could not read the routes of {source_id}/{schema}/{table}: {exc}"
            ) from exc

    # ------------------------------------------------------------------
    def publish_event(self, event: CDCEvent) -> int:
        """Bridge one CDC event into transform-worker tasks.

        Returns the number of tasks STAGED (0 if the table has no routes).
        Raises RouteLookupError when the routes could not be read.

        2026-08-28: this used to XADD synchronously and return only once
        the event was durably queued. It now just appends to an in-memory
        buffer that flush() sends as one Redis pipeline -- a genuine
        change in when durability happens, made safe by construction: the
        caller (worker.py's _stream_source) only advances its LSN
        checkpoint for events that were part of a flush() call that has
        already returned, so nothing is ever checkpointed before it's
        durable (in the stream, or the fallback DB via flush()). If the
        process crashes between publish_event() and the next flush(), the
        binlog reader simply re-reads those events on restart from the
        last-checkpointed LSN -- the same at-least-once behavior the
        synchronous path already relied on for its OWN crash window
        (between XADD succeeding and the checkpoint sync interval firing).
        """
        routes = self._resolve_routes(event.source_id, event.schema_name, event.table_name)
        if not routes:
            return 0

        # CDCTransformTask (transform-worker/loader.py) expects per-event dicts:
        #   {"op": "INSERT"|"UPDATE"|"DELETE", "before": {...}|None, "after": {...}|None}
        op_map = {"c": "INSERT", "u": "UPDATE", "d": "DELETE"}
        evt = {
            "op": op_map.get(event.op, event.op.upper()),
            "before": event.before,
            "after": event.after,
        }
        pushed = 0
        for route in routes:
            connection_id = route.get("connection_id")
            task = {
                "type": "cdc_transform",
                "connection_id": connection_id,
                "events": [evt],
                "transform_steps": route.get("transform_steps") or [],
                "dest_schema": route.get("dest_schema") or "dw",
                "dest_table": route.get("dest_table") or event.table_name,
                "primary_key": route.get("primary_key") or "id",
                "destination": route.get("destination") or {},
                "dest_connector_type": (route.get("destination") or {}).get("connector_type", "postgres"),
                # Bug #22 fix: without this the transform-worker's
                # _get_source_schema() got an empty dict, defaulting
                # connector_type="" -> zero-column Arrow schema -> every
                # CDC-driven Iceberg write failed. See TransformRoute.source
                # in control-plane/app/api/internal.py.
                "source": route.get("source") or {},
                "source_schema": event.schema_name,
            }
            stream_key = self._stream_key(connection_id)
            # default=str: event.before/after carry raw driver types
            # (Decimal for MySQL DECIMAL/NUMERIC columns, etc.) that plain
            # json.dumps can't serialize -- mirrors the same default=str
            # already used by CDCEvent.to_redis_dict() for exactly this
            # reason. Without it, every CDC event on a table with such a
            # column raised TypeError, so the event was dropped with no
            # persistence path at all (found live: 0 tasks pushed for
            # fusion_e2e.orders, whose amount column is DECIMAL).
            self._pending.append((stream_key, task, connection_id))
            pushed += 1
        return pushed

    def pending_count(self) -> int:
        return len(self._pending)

    def flush(self) -> None:
        """Send every staged task in one Redis pipeline round-trip instead
        of one XADD per event. A failed XADD goes to the durable SQLite
        queue. When this returns, every task is in the stream or in that
        queue, so the caller may advance its LSN checkpoint. If neither
        took a task it stays staged and this raises.
        """
        if not self._pending:
            return
        batch = self._pending
        self._pending = []
        pipe = self._redis.pipeline(transaction=False)
        for stream_key, task, _connection_id in batch:
            # No MAXLEN: it removes entries nobody has read yet. trim_acknowledged() frees memory.
            pipe.xadd(stream_key, {"task": json.dumps(task, default=str)})
        try:
            results = pipe.execute(raise_on_error=False)
        except Exception as exc:
            # 2026-08-28: the whole pipeline transport failed (e.g. Redis
            # connection drop mid-flush) -- every task in this batch needs
            # the same fallback treatment as an individual XADD failure.
            log.warning("transform bridge: pipeline execute failed for %d "
                        "task(s), falling back individually: %s", len(batch), exc)
            results = [exc] * len(batch)
        not_stored: List[tuple[str, dict, str]] = []
        for (stream_key, task, connection_id), result in zip(batch, results):
            if not isinstance(result, Exception):
                now = time.time()
                if self._active_marked.get(connection_id, 0) <= now:
                    try:
                        self._redis.sadd(ACTIVE_CONNECTIONS_SET, connection_id)
                        self._active_marked[connection_id] = now + self._cache_ttl
                    except Exception:
                        pass
                continue
            # 2026-07-25 fix (Bug #21): this used to just log and move on,
            # permanently dropping the task. Confirmed live: a ~5-minute
            # Redis outage (OOMKilled pod, no PVC) silently lost every
            # single CDC-driven change for that window with zero recovery
            # -- the sibling XADD path's fallback_events table only
            # replays into the cdc:* stream, never back into
            # fusion:transforms:*, so it did nothing for the actual
            # Iceberg-writing pipeline. Persist to the SAME durable
            # SQLite fallback the worker already has (independent table,
            # see fallback_queue.py) so periodic drain can safely re-XADD
            # it once Redis is reachable again, instead of losing it.
            try:
                if self._fallback is None:
                    raise RuntimeError("no fallback queue is configured")
                self._fallback.enqueue_bridge_task(stream_key, task)
                log.warning("transform bridge XADD failed, queued to durable "
                            "fallback instead of dropping: %s", result)
            except Exception:
                log.exception("transform bridge: neither Redis (%s) nor the fallback queue took a task", result)
                not_stored.append((stream_key, task, connection_id))
        if not_stored:
            self._pending = not_stored + self._pending
            raise RuntimeError(f"{len(not_stored)} task(s) could not be stored")

    def trim_acknowledged(self) -> None:
        """Remove entries that every consumer group has read and acknowledged."""
        for connection_id in list(self._active_marked):
            key = self._stream_key(connection_id)
            boundaries = []
            for group in self._redis.xinfo_groups(key):
                # Read after the group's last delivered entry, so an entry delivered in
                # between only makes the boundary lower.
                oldest_pending = self._redis.xpending(key, group["name"])["min"]
                boundaries.append(_entry_id(oldest_pending or group["last-delivered-id"]))
            if boundaries:
                lowest = min(boundaries)
                self._redis.xtrim(key, minid=f"{lowest[0]}-{lowest[1]}", approximate=False)

    def flush_cache(self) -> None:
        self._route_cache.clear()


def _entry_id(value) -> tuple[int, int]:
    text = value.decode() if isinstance(value, bytes) else value
    time_ms, _, number = text.partition("-")
    return int(time_ms), int(number or 0)
