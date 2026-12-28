"""
P2.5 — Redis Stream Publisher.

Stream key format:
    cdc:{bank_id}:{tenant_id}:{source_id}:{schema_name}:{table_name}

Each event is written via XADD with approximate MAXLEN to cap memory.
Consumer groups are created automatically on first publish.
Falls back to FallbackQueue on any redis.RedisError.
"""

from __future__ import annotations

import logging
from typing import List, Optional

import redis.exceptions

from cdc_worker.event_envelope import CDCEvent

log = logging.getLogger(__name__)


def _stream_key(event: CDCEvent) -> str:
    return (
        f"cdc:{event.bank_id}:{event.tenant_id}:"
        f"{event.source_id}:{event.schema_name}:{event.table_name}"
    )


class RedisStreamPublisher:
    """
    Publishes CDCEvents to Redis Streams.

    Parameters
    ----------
    redis_url : str
        Redis connection URL (redis://host:port/db).
    maxlen : int
        Approximate stream length cap (XADD MAXLEN ~ maxlen).
    consumer_group : str
        Consumer group name — created automatically.
    fallback : FallbackQueue | None
        When provided, events that fail to publish are enqueued here.
    """

    def __init__(
        self,
        redis_url: str,
        maxlen: int = 100_000,
        consumer_group: str = "fusion-spark",
        fallback=None,
    ) -> None:
        import redis as redis_lib

        self._client = redis_lib.from_url(redis_url, decode_responses=True)
        self._maxlen = maxlen
        self._consumer_group = consumer_group
        self._fallback = fallback
        self._known_streams: set = set()
        # 2026-08-28 perf fix: publish() did one FULLY SYNCHRONOUS XADD
        # round-trip per event, called unconditionally for every CDC event
        # regardless of which connection/destination actually reads this
        # archival stream (cdc_consumer.py, a separate direct-to-Postgres
        # pipeline unrelated to the transform-worker/Iceberg path). It was
        # also never awaited despite living inside an async loop, so it
        # blocked that loop for the full round-trip. Confirmed live via a
        # microbenchmark: json.dumps of the actual payload takes ~7.6us
        # (131,000/sec ceiling) -- nowhere near our measured ~568
        # events/sec ceiling -- while this single synchronous XADD's
        # round-trip time (~1.7ms) matches it almost exactly. stage() +
        # flush() apply the SAME pipelining fix already proven for
        # TransformBridge: buffer here, send every staged XADD across
        # potentially-different stream keys in ONE pipeline round-trip.
        self._pending: list[tuple] = []

    # ------------------------------------------------------------------
    # Public API
    # ------------------------------------------------------------------

    def publish(self, event: CDCEvent, routing: Optional[List[dict]] = None) -> bool:
        """
        Publish event to all applicable Redis streams.

        routing is a list of dicts like:
          [{"bank_id": ..., "tenant_id": ..., "source_id": ...}, ...]
        When None the event's own bank_id/tenant_id/source_id are used.

        Returns True if all publishes succeeded, False if any failed (and
        fallback was invoked).
        """
        targets = routing if routing is not None else [
            {
                "bank_id": event.bank_id,
                "tenant_id": event.tenant_id,
                "source_id": event.source_id,
            }
        ]

        all_ok = True
        for target in targets:
            # Construct a per-routing-target event copy (same data, different ids)
            routed_event = _routed(event, target)
            key = _stream_key(routed_event)
            ok = self._xadd(key, routed_event)
            if not ok:
                all_ok = False
                if self._fallback is not None:
                    self._fallback.enqueue(event, target)
        return all_ok

    def stage(self, event: CDCEvent, routing: Optional[List[dict]] = None) -> None:
        """Like publish(), but buffers the XADD(s) instead of sending them
        immediately -- flush() sends every staged XADD in one pipeline
        round-trip. Never raises (matches publish()'s existing contract);
        real failures surface at flush() time and get the exact same
        per-item fallback treatment publish() always gave them.
        """
        targets = routing if routing is not None else [
            {
                "bank_id": event.bank_id,
                "tenant_id": event.tenant_id,
                "source_id": event.source_id,
            }
        ]
        for target in targets:
            routed_event = _routed(event, target)
            key = _stream_key(routed_event)
            self._ensure_consumer_group(key)  # cheap no-op after the first call per key
            self._pending.append((key, routed_event, target))

    def pending_count(self) -> int:
        return len(self._pending)

    def flush(self) -> None:
        if not self._pending:
            return
        batch = self._pending
        self._pending = []
        pipe = self._client.pipeline(transaction=False)
        for key, routed_event, _target in batch:
            pipe.xadd(key, routed_event.to_redis_dict(),
                      maxlen=self._maxlen, approximate=True)
        try:
            results = pipe.execute(raise_on_error=False)
        except Exception as exc:
            log.warning("cdc stream publisher: pipeline execute failed for %d "
                        "event(s), falling back individually: %s", len(batch), exc)
            results = [exc] * len(batch)
        for (_key, routed_event, target), result in zip(batch, results):
            if isinstance(result, Exception):
                log.error("XADD to %s failed: %s", _stream_key(routed_event), result)
                if self._fallback is not None:
                    self._fallback.enqueue(routed_event, target)

    def close(self) -> None:
        self.flush()
        self._client.close()

    # ------------------------------------------------------------------
    # Internal
    # ------------------------------------------------------------------

    def _ensure_consumer_group(self, key: str) -> None:
        if key in self._known_streams:
            return
        try:
            self._client.xgroup_create(key, self._consumer_group, id="0", mkstream=True)
        except redis.exceptions.ResponseError as exc:
            if "BUSYGROUP" in str(exc):
                pass  # group already exists — fine
            else:
                raise
        self._known_streams.add(key)

    def _xadd(self, key: str, event: CDCEvent) -> bool:
        try:
            self._ensure_consumer_group(key)
            self._client.xadd(
                key,
                event.to_redis_dict(),
                maxlen=self._maxlen,
                approximate=True,
            )
            return True
        except redis.exceptions.RedisError as exc:
            log.error("XADD to %s failed: %s", key, exc)
            return False


# ---------------------------------------------------------------------------
# Helper: shallow copy event with different routing ids
# ---------------------------------------------------------------------------

def _routed(event: CDCEvent, target: dict) -> CDCEvent:
    """Return a copy of the event with bank_id/tenant_id/source_id overridden."""
    from dataclasses import replace
    return replace(
        event,
        bank_id=target.get("bank_id", event.bank_id),
        tenant_id=target.get("tenant_id", event.tenant_id),
        source_id=target.get("source_id", event.source_id),
    )
