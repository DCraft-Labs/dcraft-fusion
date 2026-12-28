"""
P2.7 — Async Worker main loop.

Responsibilities:
1. Load assigned sources from the control-plane API
2. Load routing table (schema.table → [tenant assignments])
3. Semaphore-gated connector coroutine startup
4. Per-source exception isolation
5. Background loops:
   - checkpoint_sync_loop  (every CHECKPOINT_SYNC_INTERVAL seconds)
   - fallback_drain_loop   (every FALLBACK_DRAIN_INTERVAL seconds)
   - heartbeat             (HeartbeatSender)
"""

from __future__ import annotations

import asyncio
import json
import logging
import time
from contextlib import aclosing
from typing import Dict, List, Optional

from cdc_worker.checkpoint import LocalCheckpointManager, CentralCheckpointSync
from cdc_worker.config import settings
from cdc_worker.fallback_queue import FallbackQueue
from cdc_worker.heartbeat import HeartbeatSender
from cdc_worker.metrics import METRICS, start_metrics_server
from cdc_worker.redis_publisher import RedisStreamPublisher
from cdc_worker.routing import RoutingTable
from cdc_worker.transform_bridge import TransformBridge

log = logging.getLogger(__name__)

# Redis pub/sub channel for control-plane → worker commands
COMMAND_CHANNEL = "fusion:commands"
ASSIGNMENT_CHECK_S = 60  # a stop command can get lost

class Worker:
    """
    Main CDC Worker.

    Usage::

        worker = Worker()
        await worker.run()

    Or for controlled teardown::

        worker = Worker()
        task = asyncio.ensure_future(worker.run())
        # ...
        await worker.stop()
    """

    def __init__(
        self,
        config=None,
        local_checkpoint: Optional[LocalCheckpointManager] = None,
        fallback_queue: Optional[FallbackQueue] = None,
        publisher: Optional[RedisStreamPublisher] = None,
    ) -> None:
        self._cfg = config or settings
        self._local_ckpt = local_checkpoint or LocalCheckpointManager(self._cfg.CHECKPOINT_DB_PATH)
        self._fallback = fallback_queue or FallbackQueue(self._cfg.FALLBACK_DB_PATH)
        self._publisher = publisher or RedisStreamPublisher(
            redis_url=self._cfg.REDIS_URL,
            maxlen=self._cfg.REDIS_STREAM_MAXLEN,
            fallback=self._fallback,
        )
        self._semaphore = asyncio.Semaphore(self._cfg.MAX_CONCURRENT_TABLES)
        self._heartbeat = HeartbeatSender(
            control_plane_url=self._cfg.CONTROL_PLANE_URL,
            worker_token=self._cfg.WORKER_TOKEN,
            worker_id=self._cfg.WORKER_ID,
            interval=self._cfg.HEARTBEAT_INTERVAL,
        )
        self._central_sync = CentralCheckpointSync(
            control_plane_url=self._cfg.CONTROL_PLANE_URL,
            worker_token=self._cfg.WORKER_TOKEN,
            worker_id=self._cfg.WORKER_ID,
        )
        self._routing_table = RoutingTable(
            control_plane_url=self._cfg.CONTROL_PLANE_URL,
            worker_token=self._cfg.WORKER_TOKEN,
            worker_id=self._cfg.WORKER_ID,
        )
        # CDC → transform-worker bridge (LPUSH cdc_transform tasks to
        # fusion:transforms:normal so the transform-worker BRPOPs them).
        # Shares the publisher's redis client so we don't open a second pool.
        self._bridge = TransformBridge(
            control_plane_url=self._cfg.CONTROL_PLANE_URL,
            worker_token=self._cfg.WORKER_TOKEN,
            worker_id=self._cfg.WORKER_ID,
            redis_client=self._publisher._client,
            # Bug #21 fix: share the same durable fallback the publisher uses
            # so a Redis outage no longer silently drops bridge tasks.
            fallback=self._fallback,
        )
        self._running = False
        self._source_tasks: Dict[str, asyncio.Task] = {}

    # ------------------------------------------------------------------
    # Lifecycle
    # ------------------------------------------------------------------

    async def run(self) -> None:
        """Start the worker and block until stop() is called."""
        self._running = True
        log.info("Worker %s starting", self._cfg.WORKER_ID)

        self._heartbeat.start()

        # Seed the routing table from control plane; errors are non-fatal
        await self._routing_table.fetch_and_reload()
        self._routing_table.start_auto_refresh()

        sources = await self._fetch_sources()
        log.info("Loaded %d assigned source(s)", len(sources))

        # Launch one coroutine per source (isolated)
        for source in sources:
            task = asyncio.ensure_future(self._run_source(source))
            self._source_tasks[source.get("source_id", str(id(source)))] = task

        # Background loops
        sync_task = asyncio.ensure_future(self._checkpoint_sync_loop())
        drain_task = asyncio.ensure_future(self._fallback_drain_loop())

        assignment_task = asyncio.ensure_future(self._assignment_loop())

        # Redis pub/sub command listener (receives start-streaming / stop-streaming)
        cmd_task = asyncio.ensure_future(self._command_listener())

        # Lightweight HTTP server for /internal/start-streaming POST from control plane
        http_task = asyncio.ensure_future(self._start_http_server())

        # Wait until all tasks complete (or stop() cancels them)
        all_tasks = list(self._source_tasks.values()) + [sync_task, drain_task, assignment_task, cmd_task, http_task]
        try:
            await asyncio.gather(*all_tasks, return_exceptions=True)
        finally:
            await self._heartbeat.stop()
            log.info("Worker %s stopped", self._cfg.WORKER_ID)

    async def stop(self) -> None:
        """Signal graceful shutdown."""
        self._running = False
        for task in self._source_tasks.values():
            task.cancel()
        await self._heartbeat.stop()

    # ------------------------------------------------------------------
    # Source runner (exception-isolated)
    # ------------------------------------------------------------------

    async def _run_source(self, source: dict) -> None:
        """Run one source's stream_events() loop, self-healing from crashes.

        Previously a single exception here (e.g. one malformed row) was
        caught, logged, and the coroutine returned — leaving a *finished*
        task sitting in self._source_tasks forever. _handle_start_streaming
        only checks `source_id in self._source_tasks`, so every later
        start-streaming poll reported "already running" for a source that
        was actually dead, with no retry and nothing visible beyond one log
        line (confirmed live: cdc_events_total stopped incrementing and the
        binlog checkpoint froze, while the poll loop kept insisting the
        source was fine). Now we retry with backoff, and always drop the
        task from self._source_tasks on exit so a later start-streaming
        poll (or the loop above) can bring the source back.
        """
        source_id = source.get("source_id", "unknown")
        attempt = 0
        try:
            while self._running:
                attempt += 1
                try:
                    async with self._semaphore:
                        connector = self._build_connector(source)
                        await self._stream_source(source_id, connector)
                    return  # stream_events() ended on its own — not an error
                except asyncio.CancelledError:
                    log.info("Source %s cancelled", source_id)
                    return
                except Exception as exc:
                    if attempt >= self._cfg.SOURCE_MAX_RETRIES:
                        log.error(
                            "Source %s crashed %d times in a row, giving up for now "
                            "(will retry on the next start-streaming poll): %s",
                            source_id, attempt, exc, exc_info=True,
                        )
                        return
                    delay = min(
                        self._cfg.SOURCE_RETRY_BACKOFF_BASE_SECONDS * (2 ** (attempt - 1)),
                        self._cfg.SOURCE_RETRY_BACKOFF_MAX_SECONDS,
                    )
                    log.error(
                        "Source %s crashed (attempt %d/%d), restarting in %.0fs: %s",
                        source_id, attempt, self._cfg.SOURCE_MAX_RETRIES, delay, exc,
                        exc_info=True,
                    )
                    await asyncio.sleep(delay)
        finally:
            self._source_tasks.pop(source_id, None)

    async def _stream_source(self, source_id: str, connector) -> None:
        """Iterate connector events, publish them, and update checkpoints.

        2026-08-28: TransformBridge.publish_event() now only STAGES tasks
        (see its docstring) -- flush() is what actually sends them, in one
        Redis pipeline per flush instead of one round-trip per event. The
        checkpoint for an event must not advance until flush() has
        returned for the batch containing it, or a crash between staging
        and flushing would let the binlog reader move past an LSN whose
        event was never actually made durable anywhere. So checkpoints for
        events currently staged-but-not-yet-flushed are held in
        `pending_ckpts` and only applied right after the flush() call that
        covers them -- same durability guarantee as the old per-event
        synchronous path, just batched.
        """
        pending_ckpts: list[tuple[str, str, str]] = []
        last_flush = time.monotonic()
        flush_size = settings.TRANSFORM_BRIDGE_FLUSH_SIZE
        flush_interval = settings.TRANSFORM_BRIDGE_FLUSH_INTERVAL_S

        def _flush_and_checkpoint() -> None:
            nonlocal last_flush
            # 2026-08-28: _publisher used to XADD synchronously per event
            # (see redis_publisher.py's stage()/flush() docstring for the
            # measured impact -- this alone accounted for the bulk of our
            # per-event cost). Flushing it alongside the bridge, at the
            # same checkpoint-safe points, gives it the identical
            # durability guarantee: the checkpoint only advances once both
            # buffers have been sent (or individually fallen back).
            self._publisher.flush()
            self._bridge.flush()
            # 2026-08-28: was calling self._local_ckpt.set() (one sqlite
            # commit each) once per buffered event -- for a flush covering
            # thousands of events that's thousands of serial commits on the
            # event loop thread. Only the latest lsn per (schema, table)
            # actually matters as a checkpoint, so collapse to one row per
            # table first, then write them all in the single transaction
            # set_batch_atomic() already provides (it existed but wasn't
            # being used here).
            latest: dict[tuple[str, str], str] = {}
            for schema, table, lsn in pending_ckpts:
                latest[(schema, table)] = lsn
            if latest:
                self._local_ckpt.set_batch_atomic(
                    source_id, [(schema, table, lsn) for (schema, table), lsn in latest.items()]
                )
            pending_ckpts.clear()
            last_flush = time.monotonic()

        connector.flush = _flush_and_checkpoint
        # aclosing: when an event cannot be stored, the connector closes before the retry opens
        # a new one.
        async with aclosing(connector.stream_events()) as events:
            async for event in events:
                if not self._running:
                    break
                routing = await self._get_routing(source_id, event.schema_name, event.table_name)
                if routing:
                    # 2026-08-28: root-caused a Redis PEL leak (19.7M+ unacked
                    # entries, eventually OOM-killing Redis) to this call.
                    # _get_routing() falls back to a synthetic self-route
                    # ({"source_id": source_id}) when the RoutingTable has no
                    # real entry for (schema, table) -- which is exactly the
                    # case for every source that ISN'T part of a configured
                    # pg-source->pg-dest realtime connection (e.g. this
                    # MySQL->Iceberg source). That synthetic route made this
                    # call fire unconditionally for every event on every
                    # source, writing into the legacy cdc:{bank}:{tenant}:
                    # {source}:{schema}:{table} stream that cdc_consumer.py
                    # reads. cdc_consumer.py's _route() has no real
                    # source_to_dest entry for a source with no real pg-dest,
                    # so it hits `dest_conn is None` and skips the message
                    # WITHOUT acking it -- leaving it pending forever. Turned
                    # out the dominant case wasn't even the fallback: the
                    # control plane hands back a per-source self-mirror
                    # wildcard entry (schema="*", table="*", source_id=<that
                    # source>) for EVERY source with a realtime pg-dest
                    # connection, and lookup() used to return ALL of them to
                    # ANY caller since it's keyed only by (schema, table) --
                    # so this MySQL source's events were also being staged
                    # under the unrelated Postgres source's stream key (and
                    # vice versa), where they had no destination either.
                    # lookup() now filters entries to this event's own
                    # source_id (see routing.py). Only stage to the legacy
                    # stream when a real, source-matching route exists; the
                    # transform-bridge/Iceberg path below is unaffected since
                    # it never relied on this signal.
                    real_routing_entries = self._routing_table.lookup(
                        event.schema_name, event.table_name, source_id=source_id
                    )
                    if real_routing_entries:
                        self._publisher.stage(event, routing=real_routing_entries)
                    # Bridge into the transform-worker queue.
                    # Bug found live (v1.3.9 CDC-streams test): publish_event()
                    # returning 0 (no route matched / route fetch failed) is NOT
                    # an exception -- the old bare except-and-debug-log here gave
                    # zero visibility into that silent no-op case, which is
                    # exactly the failure mode that made this bug hard to find.
                    try:
                        pushed = self._bridge.publish_event(event)
                        if pushed == 0:
                            log.warning(
                                "transform bridge: 0 tasks pushed for %s.%s (source=%s) — "
                                "no matching route",
                                event.schema_name, event.table_name, event.source_id,
                            )
                    except Exception:
                        log.exception(
                            "transform bridge raised for event %s (source=%s, %s.%s)",
                            event.event_id, event.source_id, event.schema_name, event.table_name,
                        )
                        raise  # the source restarts and reads the event again
                    # Record metrics for the event
                    METRICS.record_event(
                        tenant=event.tenant_id,
                        source=event.source_id,
                        schema=event.schema_name,
                        table=event.table_name,
                        op=event.op,
                        ts_ms=event.ts_ms,
                    )
                else:
                    log.debug("No routing for %s.%s — skipping", event.schema_name, event.table_name)
                pending_ckpts.append((event.schema_name, event.table_name, event.lsn))
                if (self._bridge.pending_count() >= flush_size
                        or self._publisher.pending_count() >= flush_size
                        or (time.monotonic() - last_flush) >= flush_interval):
                    _flush_and_checkpoint()
        # Loop ended (stream_events() returned, or self._running went
        # False) -- flush whatever's still staged so nothing sits
        # unflushed (and un-checkpointed) past this coroutine's lifetime.
        _flush_and_checkpoint()

    # ------------------------------------------------------------------
    # Background loops
    # ------------------------------------------------------------------

    async def _checkpoint_sync_loop(self) -> None:
        while self._running:
            await asyncio.sleep(self._cfg.CHECKPOINT_SYNC_INTERVAL)
            for source_id in list(self._source_tasks.keys()):
                try:
                    await self._central_sync.push(self._local_ckpt, source_id)
                except Exception as exc:
                    log.warning("checkpoint sync failed for %s: %s", source_id, exc)

    async def _fallback_drain_loop(self) -> None:
        while self._running:
            await asyncio.sleep(self._cfg.FALLBACK_DRAIN_INTERVAL)
            try:
                flushed = self._fallback.drain(self._publisher)
                if flushed:
                    log.info("Fallback drained %d event(s)", flushed)
            except Exception as exc:
                log.warning("fallback drain error: %s", exc)
            # Bug #21 fix: also drain any transform-bridge tasks that
            # couldn't be LPUSHed during a Redis outage -- independent of the
            # event drain above, since they target fusion:transforms:* not
            # the cdc:* streams.
            try:
                bridge_flushed = self._fallback.drain_bridge_tasks(self._publisher._client)
                if bridge_flushed:
                    log.info("Fallback drained %d bridge task(s)", bridge_flushed)
            except Exception as exc:
                log.warning("bridge fallback drain error: %s", exc)
            try:
                self._bridge.trim_acknowledged()
            except Exception as exc:
                log.warning("could not trim the transform streams: %s", exc)

    # ------------------------------------------------------------------
    # Redis pub/sub command listener
    # ------------------------------------------------------------------

    async def _command_listener(self) -> None:
        """
        Subscribe to the Redis `fusion:commands` channel.
        The control plane publishes JSON commands like:
          {"action": "start-streaming", "connection_id": "..."}
          {"action": "stop-streaming", "connection_id": "..."}
        """
        import redis.asyncio as aioredis

        try:
            r = aioredis.from_url(self._cfg.REDIS_URL, decode_responses=True)
            pubsub = r.pubsub()
            await pubsub.subscribe(COMMAND_CHANNEL)
            log.info("Subscribed to Redis channel %s", COMMAND_CHANNEL)

            async for message in pubsub.listen():
                if not self._running:
                    break
                if message["type"] != "message":
                    continue
                try:
                    cmd = json.loads(message["data"])
                    action = cmd.get("action", "")
                    connection_id = cmd.get("connection_id", "")
                    log.info("Received command: action=%s connection_id=%s", action, connection_id)

                    if action == "start-streaming":
                        await self._handle_start_streaming(connection_id)
                    elif action == "stop-streaming":
                        await self._handle_stop_streaming(connection_id)
                    else:
                        log.warning("Unknown command action: %s", action)
                except json.JSONDecodeError:
                    log.warning("Invalid JSON on command channel: %s", message["data"])
                except Exception as exc:
                    log.error("Error handling command: %s", exc, exc_info=True)

            await pubsub.unsubscribe(COMMAND_CHANNEL)
            await r.aclose()
        except Exception as exc:
            log.error("Command listener failed: %s", exc, exc_info=True)

    # ------------------------------------------------------------------
    # HTTP server for /internal/start-streaming POST
    # ------------------------------------------------------------------

    async def _start_http_server(self) -> None:
        """
        Lightweight HTTP server on port 8081 (configurable) so the control plane
        can POST /internal/start-streaming with {"connection_id": "..."}.
        """
        from aiohttp import web

        async def handle_start_streaming(request: web.Request) -> web.Response:
            try:
                body = await request.json()
                connection_id = body.get("connection_id", "")
                if not connection_id:
                    return web.json_response({"error": "connection_id required"}, status=400)
                await self._handle_start_streaming(connection_id)
                return web.json_response({"ok": True, "connection_id": connection_id})
            except Exception as exc:
                log.error("HTTP start-streaming error: %s", exc, exc_info=True)
                return web.json_response({"error": str(exc)}, status=500)

        async def handle_health(request: web.Request) -> web.Response:
            return web.json_response({
                "status": "healthy",
                "worker_id": self._cfg.WORKER_ID,
                "active_sources": list(self._source_tasks.keys()),
            })

        app = web.Application()
        app.router.add_post("/internal/start-streaming", handle_start_streaming)
        app.router.add_get("/health", handle_health)

        port = int(getattr(self._cfg, "HTTP_PORT", 8081))
        runner = web.AppRunner(app)
        await runner.setup()
        site = web.TCPSite(runner, "0.0.0.0", port)
        try:
            await site.start()
            log.info("Worker HTTP server listening on port %d", port)
            # Keep running until worker stops
            while self._running:
                await asyncio.sleep(1)
        finally:
            await runner.cleanup()

    # ------------------------------------------------------------------
    # Dynamic source start/stop handlers
    # ------------------------------------------------------------------

    async def _handle_start_streaming(self, connection_id: str) -> None:
        """
        Handle a start-streaming command: re-fetch sources from the control plane
        and start any new sources not already running.
        """
        log.info("Handling start-streaming for connection_id=%s", connection_id)
        sources = await self._fetch_sources()
        for source in sources:
            source_id = source.get("source_id", "")
            if source_id and source_id not in self._source_tasks:
                log.info("Starting new source %s (triggered by connection %s)", source_id, connection_id)
                task = asyncio.ensure_future(self._run_source(source))
                self._source_tasks[source_id] = task
            elif source_id in self._source_tasks:
                log.info("Source %s already running", source_id)

    async def _handle_stop_streaming(self, connection_id: str) -> None:
        """
        Handle a stop-streaming command: cancel the source task if running.
        In the current model, connection_id maps to a source via the control plane.
        For now, we re-fetch sources and cancel any that are no longer assigned.
        """
        log.info("Handling stop-streaming for connection_id=%s", connection_id)
        await self._stop_unassigned()

    async def _assignment_loop(self) -> None:
        while self._running:
            await asyncio.sleep(ASSIGNMENT_CHECK_S)
            await self._stop_unassigned()

    async def _stop_unassigned(self) -> None:
        try:
            sources = await self._fetch_assigned()
        except Exception as exc:
            log.warning("Could not check the assigned sources, so none is stopped: %s", exc)
            return
        active_source_ids = {s.get("source_id") for s in sources}
        for source_id in list(self._source_tasks.keys()):
            if source_id not in active_source_ids:
                log.info("Stopping source %s (no longer assigned)", source_id)
                self._source_tasks[source_id].cancel()
                del self._source_tasks[source_id]

    # ------------------------------------------------------------------
    # Helpers (overridable in tests)
    # ------------------------------------------------------------------

    async def _fetch_sources(self) -> List[dict]:
        """Fetch assigned sources from the control plane.  Returns [] on error."""
        try:
            return await self._fetch_assigned()
        except Exception as exc:
            log.error("Could not fetch sources from control plane: %s", exc)
            return []

    async def _fetch_assigned(self) -> List[dict]:
        import httpx
        headers = {
            "X-Worker-Token": self._cfg.WORKER_TOKEN,
            "X-Worker-ID": self._cfg.WORKER_ID,
        }
        async with httpx.AsyncClient() as client:
            resp = await client.get(
                f"{self._cfg.CONTROL_PLANE_URL}/api/v1/internal/workers/{self._cfg.WORKER_ID}/sources",
                headers=headers,
                timeout=10.0,
            )
            resp.raise_for_status()
            sources = resp.json()
        # The Rust capture worker loads and reads these (CAPTURE_FIRST_LOAD). Reading them here
        # too would send every change twice.
        by_capture = [s.get("source_id") for s in sources if s.get("first_load")]
        if by_capture:
            log.warning("Not reading %s: the Rust capture worker does (CAPTURE_FIRST_LOAD)", ", ".join(map(str, by_capture)))
            sources = [s for s in sources if not s.get("first_load")]
        # A PostgreSQL source without an active connection is not read: its slot holds the
        # changes during a pause, and can be dropped once the last connection is gone.
        return [
            s for s in sources
            if s.get("assigned_tables") or s.get("connector_type", "").lower() not in ("postgres", "postgresql")
        ]

    async def _get_routing(self, source_id: str, schema_name: str, table_name: str) -> List[dict]:
        """Return routing targets for a (schema, table) from the RoutingTable."""
        entries = self._routing_table.lookup(schema_name, table_name, source_id=source_id)
        if entries:
            return entries
        # Fall back to self-routing (single-tenant / unconfigured case)
        return [{"source_id": source_id}]

    def _build_connector(self, source: dict):
        """Instantiate the right connector for a source config dict."""
        connector_type = source.get("connector_type", "").lower()
        if (source.get("ssh_config") or {}).get("tunnel_host") and connector_type != "mysql":
            raise ValueError(f"This worker cannot read a {connector_type} source through an SSH tunnel. "
                             "The Rust capture worker can: add its type to CAPTURE_FIRST_LOAD")
        from connectors.tls import NO_TLS, needs_tls
        if needs_tls(source.get("ssl_enabled"), source.get("ssl_config")):
            raise ValueError(NO_TLS)
        if connector_type == "mysql":
            from connectors.mysql import MySQLConnector
            return MySQLConnector(source, self._local_ckpt)
        elif connector_type in ("postgresql", "postgres"):
            from connectors.postgres import PostgresConnector
            return PostgresConnector(source, self._local_ckpt)
        elif connector_type == "mongodb":
            from connectors.mongodb import MongoDBConnector
            return MongoDBConnector(source, self._local_ckpt)
        elif connector_type == "polling":
            from connectors.polling import PollingConnector
            return PollingConnector(source, self._local_ckpt)
        else:
            raise ValueError(f"Unknown connector_type: {connector_type!r}")

# ---------------------------------------------------------------------------
# CLI entry point — `python -m cdc_worker.worker`
# ---------------------------------------------------------------------------

if __name__ == "__main__":
    import signal

    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s %(levelname)s %(name)s — %(message)s",
    )

    # Start metrics server (Prometheus)
    start_metrics_server()

    worker = Worker()

    def _shutdown(sig, frame):
        log.info("Received signal %s — initiating graceful shutdown", sig)
        asyncio.get_event_loop().create_task(worker.stop())

    signal.signal(signal.SIGTERM, _shutdown)
    signal.signal(signal.SIGINT, _shutdown)

    asyncio.run(worker.run())
