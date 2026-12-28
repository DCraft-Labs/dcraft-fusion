#!/usr/bin/env python3
"""
Transform Worker — applies the changes of connections whose destination it writes.

The changes come from one Redis stream per connection, fusion:transforms:stream:{connection_id}. First
loads arrive there too: the capture worker does them.
"""
from __future__ import annotations

from clean_environment import hide_secrets

if __name__ == "__main__":
    hide_secrets()  # before anything else reads them

import json
import logging
import os
import signal
import sys
import threading

import redis

from cdc_stream_consumer import CDCStreamConsumer, DEAD_LETTER_QUEUE
from engine import DuckDBTransformEngine
from loader import CDCTransformTask, STOP_EVENT, _start_metrics_http_server

logging.basicConfig(
    level=os.getenv("LOG_LEVEL", "INFO"),
    format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
    stream=sys.stdout,
)
log = logging.getLogger("transform-worker")

REDIS_URL = os.environ["REDIS_URL"]
# Older releases queued first loads here, with the passwords of the source and the destination inside.
OLD_LOADS = (os.environ.get("HIGH_PRIORITY_QUEUE", "fusion:transforms:high"), "fusion:transforms:in-flight:*")
_SHOWN = {"source_schema", "source_table"}  # what the list of failed parts shows of a task
WORKER_ID = os.environ.get("WORKER_ID", "transform-worker-0")
CONTROL_PLANE_URL = os.environ.get("CONTROL_PLANE_URL", "http://fusion-control-plane-svc.fusion.svc.cluster.local:8000")


def _handle_signal(sig, _frame):
    log.info("Received signal %s — finishing the present batch, then shutting down", sig)
    STOP_EVENT.set()


def drop_old_loads(r: redis.Redis) -> int:
    """Nobody runs these loads any more, and they must not stay in Redis. Returns how many there were."""
    dropped = 0
    for pattern in OLD_LOADS:
        for key in list(r.scan_iter(match=pattern, count=1000)):
            if r.type(key) == "list":
                dropped += r.llen(key)
                r.delete(key)
    if dropped:
        log.warning("removed %d parts of first loads that an older release left in Redis. The capture worker loads tables now: "
                    "a connection whose first load had not finished needs a reload", dropped)
    return dropped


def clean_dead_loads(r: redis.Redis) -> int:
    """Failed parts of old first loads stay in the list that people see, but without the passwords inside."""
    cleaned = 0
    for raw in r.lrange(DEAD_LETTER_QUEUE, 0, -1):
        try:
            entry = json.loads(raw)
            task = json.loads(entry["payload"])
            if entry.get("type") != "initial_load" or not isinstance(task, dict) or not task.keys() - _SHOWN:
                continue
        except (ValueError, KeyError, TypeError, AttributeError):
            continue
        entry["payload"] = json.dumps({name: task[name] for name in _SHOWN if name in task})
        if r.lrem(DEAD_LETTER_QUEUE, 1, raw):  # else another worker was faster
            r.rpush(DEAD_LETTER_QUEUE, json.dumps(entry))
            cleaned += 1
    return cleaned


def main():
    signal.signal(signal.SIGTERM, _handle_signal)
    signal.signal(signal.SIGINT, _handle_signal)

    try:
        _start_metrics_http_server()
    except Exception as e:
        log.warning("Prometheus metrics server not started: %s", e)

    r = redis.from_url(REDIS_URL, decode_responses=True)
    engine = DuckDBTransformEngine()

    # v1.3.9: CDC events (per-connection Redis Streams) are handled entirely
    # on their own background thread. CDCStreamConsumer fans out across connections concurrently
    # (its own thread pool, sized by CDC_CONSUMER_CONCURRENCY) — see that
    # module's docstring for why running different connections' batches in
    # parallel is safe.
    def _process_cdc_task(task: dict) -> None:
        # Fresh CDCTransformTask per batch — cheap (the only real per-task
        # cost, IcebergWriter construction, is cached by connection_id
        # inside loader.py/iceberg_writer.py, not per CDCTransformTask
        # instance).
        CDCTransformTask(engine=engine, redis_client=r).run(task)

    shared = dict(redis_client=r, control_plane_url=CONTROL_PLANE_URL,
                  worker_token=os.environ.get("WORKER_TOKEN", ""), worker_id=WORKER_ID)
    if os.environ.get("CDC_EVENT_FORMAT", "1") == "2":
        from postgres_events import PostgresEvents
        writer = PostgresEvents(**shared, engine=engine, old_format=_process_cdc_task)
        target, args = writer.run_forever, (STOP_EVENT.is_set,)
    else:
        target, args = CDCStreamConsumer(**shared).run_forever, (_process_cdc_task, STOP_EVENT.is_set)

    cdc_thread = threading.Thread(
        target=target,
        args=args,
        name="cdc-stream-dispatch",
        daemon=True,
    )
    cdc_thread.start()

    log.info("Transform worker %s started, connections at the same time: %s", WORKER_ID, os.environ.get("CDC_CONSUMER_CONCURRENCY", "4"))
    try:
        drop_old_loads(r)
        clean_dead_loads(r)
    except redis.RedisError as exc:
        log.warning("cannot look for first loads of an older release (%s)", type(exc).__name__)
    while not STOP_EVENT.wait(1):
        if not cdc_thread.is_alive():
            raise RuntimeError("the thread that applies changes has ended")
    cdc_thread.join(10)
    log.info("Transform worker %s exiting cleanly", WORKER_ID)


if __name__ == "__main__":
    main()
