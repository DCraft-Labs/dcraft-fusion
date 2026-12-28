"""Columns that are left out must not leave the capture worker: not in Redis, not in its files, not in its log.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_columns_left_out.py --noconftest -k mariadb
"""
from __future__ import annotations

import json
import os
import subprocess
import uuid

import pytest

from test_reload_keeps_deletes import CONNECTION, ROWS, WORKER, ControlPlane, Copy, Database, free_port, pytestmark, start, until  # noqa: F401

SECRET = "SECRET-7f3a"


def everything_in(client) -> str:
    """All of Redis as text."""
    read = {"string": client.get, "hash": client.hgetall, "stream": client.xrange, "set": client.smembers,
            "list": lambda k: client.lrange(k, 0, -1), "zset": lambda k: client.zrange(k, 0, -1)}
    return "\n".join(key + repr(read[client.type(key)](key)) for key in client.scan_iter())


@pytest.mark.parametrize("kind", ["mariadb", "mysql", "postgres", "mongodb-oplog", "mongodb-stream"])
def test_left_out_columns_never_leave_the_worker(kind, start, tmp_path):  # noqa: F811
    kind, _, mode = kind.partition("-")
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    db = Database(kind, start)
    mongo = kind == "mongodb"

    def secrets_everywhere():
        """Every row gets a new secret value, so every row is also in the log with it."""
        db.do(f"db.items.updateMany({{}}, [{{$set: {{ssn: {{$concat: ['{SECRET}', '-', '$_id']}}}}}}])" if mongo
              else f"UPDATE items SET ssn = " + (f"'{SECRET}' || '-' || sku" if kind == "postgres" else f"CONCAT('{SECRET}', '-', sku)"))

    if not mongo:
        db.do("ALTER TABLE items ADD COLUMN ssn varchar(100)")
    secrets_everywhere()
    plane, copy = ControlPlane(db), Copy(port, db.key, "label")
    plane.choice = {"columns": [db.key, "name"], "renames": {"name": "label"}, "emptied": []}
    env = {**os.environ, "CONTROL_PLANE_URL": f"http://127.0.0.1:{plane.server.server_port}", "WORKER_TOKEN": "test", "WORKER_ID": "w", "REDIS_URL": f"redis://127.0.0.1:{port}/0",
           "CDC_EVENT_FORMAT": "2", "MONGO_CDC_MODE": mode, "POSTGRES_CDC": "1", "HTTP_PORT": str(free_port()),
           "CHECKPOINT_DB_PATH": str(tmp_path / "checkpoints.db"), "FALLBACK_DB_PATH": str(tmp_path / "fallback.db")}

    def clean() -> None:
        assert SECRET in db.do("print(JSON.stringify(db.items.findOne({name: 'changed'}) ?? db.items.findOne()))" if mongo else "SELECT ssn FROM items")
        assert SECRET not in everything_in(copy.redis)
        for file in tmp_path.iterdir():
            assert SECRET.encode() not in file.read_bytes(), file.name
        named = {column["name"] for columns in plane.schemas for column in columns}
        assert "label" in named and not named & {"ssn", "name"}, named

    def loaded(times: int) -> bool:
        assert not plane.stopped, plane.stopped
        copy.read()
        return copy.loads == times

    def equal() -> bool:
        return copy.read() == db.rows()

    def load_again(**keys) -> None:
        plane.table_reloads = [{"connection_id": CONNECTION, "schema_name": db.schema, "table_name": "items", "tag": str(uuid.uuid4()),
                                "key_from": None, "key_to": None, **keys}]

    with open(tmp_path / "worker.log", "w") as log:
        running = subprocess.Popen([str(WORKER)], env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            until("the first load", lambda: loaded(1))
            assert copy.rows == db.rows() and len(copy.rows) == ROWS
            clean()

            db.change()
            secrets_everywhere()
            until("the changes", equal)
            assert len(copy.rows) == ROWS - 50
            clean()

            rows = copy.loaded_rows
            load_again(key_from="sku30", key_to="sku39")
            until("the load of a part", lambda: loaded(2), 90)
            part = [k for k in db.rows() if "sku30" <= k <= "sku39"]
            assert copy.loaded_rows - rows == len(part) and copy.begins[-1] is False, "a part must not remove other rows"
            assert equal()

            plane.choice["emptied"] = [{"name": "ssn", "type": "string", "nullable": True, "precision": None, "scale": None}]
            load_again()
            until("the load of the table", lambda: loaded(3), 90)
            assert copy.begins[-1] is True and equal()
            last = next(m for _, f in reversed(copy.redis.xrange("fusion:transforms:stream:" + CONNECTION)) if (m := json.loads(f["task"]))["snapshot"] and m["events"])
            assert all(e["after"]["ssn"] is None for e in last["events"]), "columns copied earlier are emptied"
            assert SECRET not in everything_in(copy.redis)
        finally:
            running.kill()
            running.wait()
            plane.server.shutdown()
