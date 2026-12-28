"""An outbox table: each event once, in the table of its kind, in order. Changes and deletes of the outbox are not sent.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_outbox.py --noconftest
"""
from __future__ import annotations

import json
import os
import subprocess

import pytest

from test_reload_keeps_deletes import ROWS, STREAM, WORKER, ControlPlane, Database, free_port, pytestmark, redis, start, until  # noqa: F401

EVENTS = 40


@pytest.mark.parametrize("kind", ["mysql", "postgres", "mongodb-oplog", "mongodb-stream"])
def test_events_reach_their_own_tables(kind, start, tmp_path):  # noqa: F811
    kind, _, mode = kind.partition("-")
    mongo = kind == "mongodb"
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    db = Database(kind, start)
    if mongo:
        db.do("db.items.deleteMany({})")
    else:
        db.do("DELETE FROM items")
        db.do(f"ALTER TABLE items ADD COLUMN body {'jsonb' if kind == 'postgres' else 'json'}")

    def add(first: int, last: int) -> None:
        """Event n is an order when n is even, a refund when it is odd."""
        rows = [(f"e{n:04}", "order" if n % 2 == 0 else "refund", json.dumps({"n": n, "who": f"c{n}"})) for n in range(first, last)]
        if mongo:
            db.do("db.items.insertMany([" + ",".join(f"{{_id: '{k}', name: '{t}', body: {b}}}" for k, t, b in rows) + "])")
        else:
            db.do("INSERT INTO items (sku, name, body) VALUES " + ",".join(f"('{k}', '{t}', '{b}')" for k, t, b in rows))

    add(0, EVENTS)
    plane = ControlPlane(db)
    plane.outbox = {"route_column": "name", "payload_column": "body", "version": "1"}
    env = {**os.environ, "CONTROL_PLANE_URL": f"http://127.0.0.1:{plane.server.server_port}", "WORKER_TOKEN": "test", "WORKER_ID": "w", "REDIS_URL": f"redis://127.0.0.1:{port}/0",
           "CDC_EVENT_FORMAT": "2", "MONGO_CDC_MODE": mode, "POSTGRES_CDC": "1", "HTTP_PORT": str(free_port()),
           "CHECKPOINT_DB_PATH": str(tmp_path / "checkpoints.db"), "FALLBACK_DB_PATH": str(tmp_path / "fallback.db")}
    client = redis.Redis(port=port, decode_responses=True)

    def messages() -> list:
        return [json.loads(fields["task"]) for _, fields in client.xrange(STREAM)]

    def received() -> dict:
        """Each table's events in the order they first came. A repeat has the same key, so a destination keeps one."""
        found: dict = {}
        for message in messages():
            for event in message["events"]:
                found.setdefault(message["dest_table"], {}).setdefault(json.dumps(event["pk"]), event)
        return {table: list(events.values()) for table, events in found.items()}

    def arrived(total: int) -> bool:
        assert not plane.stopped, plane.stopped
        return sum(map(len, received().values())) >= total

    with open(tmp_path / "worker.log", "w") as log:
        running = subprocess.Popen([str(WORKER)], env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            until("the events of before", lambda: arrived(EVENTS))
            if mongo:
                db.do("db.items.updateMany({}, {$set: {name: 'sent'}}); db.items.deleteMany({_id: {$lt: 'e0020'}})")
            else:
                db.do("UPDATE items SET name = 'sent'")
                db.do("DELETE FROM items WHERE sku < 'e0020'")
            add(EVENTS, 2 * EVENTS)
            until("the new events", lambda: arrived(2 * EVENTS))
            found = received()
            assert set(found) == {"events_order", "events_refund"}, set(found)
            for table, odd in (("events_order", 0), ("events_refund", 1)):
                events = found[table]
                numbers = [e["after"]["n"] for e in events]
                assert sorted(numbers) == list(range(odd, 2 * EVENTS, 2)), table
                # in order as far as they were added while the worker read the log (a first load has no order)
                assert [n for n in numbers if n >= EVENTS] == list(range(EVENTS + odd, 2 * EVENTS, 2)), table
                assert all(e["op"] == "INSERT" and e["after"]["who"] == f"c{e['after']['n']}" and "body" not in e["after"] for e in events)
            assert not {m["type"] for m in messages()} & {"truncate", "snapshot_begin"}, "nothing that empties a table"
        finally:
            running.kill()
            running.wait()
            plane.server.shutdown()
