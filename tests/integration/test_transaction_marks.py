"""What a destination may rely on to commit several tables together: every `safe_pos` lies between two
transactions of the source, and every change up to it was sent before the message that carries it.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_transaction_marks.py --noconftest
"""
from __future__ import annotations

import json
import os
import subprocess

import pytest

from test_reload_keeps_deletes import ROWS, STREAM, WORKER, ControlPlane, Database, free_port, pytestmark, redis, start, until  # noqa: F401

TRANSACTIONS, EACH, BIG = 12, 150, 20  # BIG: documents of 1 MB, more than one oplog entry of MongoDB holds


def transactions(db: Database) -> None:
    for n in range(TRANSACTIONS):
        if db.kind == "mongodb":
            db.do(f"const s = db.getMongo().startSession(); const c = s.getDatabase('shop').items; s.startTransaction();"
                  f"c.insertMany([...Array({EACH}).keys()].map(i => ({{_id: 't{n}-' + i, name: 't{n}'}}))); s.commitTransaction()")
        else:
            db.do("BEGIN; INSERT INTO items VALUES " + ",".join(f"('t{n}-{i}', 't{n}')" for i in range(EACH)) + "; COMMIT")
    if db.kind == "mongodb":
        db.do(f"const s = db.getMongo().startSession(); const c = s.getDatabase('shop').items; s.startTransaction();"
              f"for (let i = 0; i < {BIG}; i++) c.insertOne({{_id: 'big-' + i, name: 'big', pad: 'x'.repeat(1024 * 1024)}}); s.commitTransaction()")
        assert int(db.do("print(db.getSiblingDB('local').oplog.rs.countDocuments({'o.partialTxn': true}))")) > 0, "the large one was not split"


@pytest.mark.parametrize("kind", ["mysql", "postgres", "mongodb-oplog", "mongodb-stream"])
def test_safe_pos_lies_between_transactions(kind, start, tmp_path):  # noqa: F811
    kind, _, mode = kind.partition("-")
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    db = Database(kind, start)
    plane = ControlPlane(db)
    env = {**os.environ, "CONTROL_PLANE_URL": f"http://127.0.0.1:{plane.server.server_port}", "WORKER_TOKEN": "test", "WORKER_ID": "w", "REDIS_URL": f"redis://127.0.0.1:{port}/0",
           "CDC_EVENT_FORMAT": "2", "MONGO_CDC_MODE": mode, "POSTGRES_CDC": "1", "HTTP_PORT": str(free_port()),
           # small messages and flushes, so that transactions are cut into many of them
           "BRIDGE_EVENTS_PER_TASK": "20", "TRANSFORM_BRIDGE_FLUSH_INTERVAL_S": "0.005", "MONGO_OPLOG_CHUNK": "8", "CDC_HEARTBEAT_S": "1",
           "CHECKPOINT_DB_PATH": str(tmp_path / "checkpoints.db"), "FALLBACK_DB_PATH": str(tmp_path / "fallback.db")}
    client = redis.Redis(port=port, decode_responses=True)

    def messages() -> list:
        return [json.loads(fields["task"]) for _, fields in client.xrange(STREAM)]

    def read() -> tuple:
        """(message number, safe_pos) of every message, and (message number, pos) of every event, by transaction."""
        marks, found = [], {}
        for at, message in enumerate(messages()):
            if "safe_pos" in message:
                marks.append((at, message["safe_pos"]))
            for event in message["events"]:
                name = event["after"]["name"]
                if name.startswith(("t", "big")):
                    found.setdefault(name, {}).setdefault(event["pk"][db.key], (at, event["pos"]))
        return marks, found

    def all_covered() -> bool:
        assert not plane.stopped, plane.stopped
        marks, found = read()
        wanted = TRANSACTIONS * EACH + (BIG if kind == "mongodb" else 0)
        return sum(map(len, found.values())) == wanted and max(s for _, s in marks) >= max(pos for rows in found.values() for _, pos in rows.values())

    with open(tmp_path / "worker.log", "w") as log:
        running = subprocess.Popen([str(WORKER)], env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            until("the first load", lambda: any(m["type"] == "snapshot_complete" for m in messages()) and sum(len(m["events"]) for m in messages()) >= ROWS)
            transactions(db)
            until("a safe_pos behind every transaction", all_covered, 90)
            marks, found = read()
            for at, safe in marks:
                for name, rows in found.items():
                    behind = [row for row, (_, pos) in rows.items() if pos <= safe]
                    assert len(behind) in (0, len(rows)), f"safe_pos {safe} of message {at} cuts {name}: {len(behind)} of {len(rows)} rows"
                    assert all(sent <= at for sent, pos in rows.values() if pos <= safe), f"{name} was sent after safe_pos {safe} of message {at}"
        finally:
            running.kill()
            running.wait()
            plane.server.shutdown()
