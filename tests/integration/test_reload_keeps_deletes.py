"""A reload must not lose what was deleted or renamed while the capture worker was down.

Runs the real worker against a throw-away database and Redis (Docker), with a small stand-in
for the control plane, and builds the copy from the messages as a destination would.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_reload_keeps_deletes.py --noconftest -k mariadb
"""
from __future__ import annotations

import json
import os
import secrets
import shutil
import socket
import subprocess
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

redis = pytest.importorskip("redis")
WORKER = Path(os.environ.get("CDC_WORKER_BINARY", Path(__file__).resolve().parents[2] / "cdc-worker-rust/target/debug/cdc_worker_rust"))
pytestmark = pytest.mark.skipif(not (shutil.which("docker") and WORKER.exists()), reason="needs Docker and a built cdc-worker-rust")

PASSWORD = secrets.token_hex(12)
ROWS = 600
CONNECTION = str(uuid.uuid4())
STREAM = "fusion:transforms:stream:" + CONNECTION
MYSQL = ("CREATE TABLE items (sku VARCHAR(40) PRIMARY KEY, name VARCHAR(100))", "CONCAT(sku, 'x')")
SQL = {"mariadb": MYSQL, "mysql": MYSQL, "postgres": ("CREATE TABLE items (sku text PRIMARY KEY, name text); ALTER TABLE items REPLICA IDENTITY FULL", "sku || 'x'")}


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def until(what: str, check, seconds: int = 60):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if result := check():
            return result
        time.sleep(0.5)
    pytest.fail(f"waited {seconds}s in vain: {what}")


class Database:
    def __init__(self, kind: str, start, log: bool = True):
        self.kind, self.port = kind, free_port()
        image, inner, env, args = {
            "mariadb": ("mariadb:11.8", 3306, {"MARIADB_ROOT_PASSWORD": PASSWORD, "MARIADB_DATABASE": "shop"}, ["--server-id=1", "--log-bin=log", "--binlog-format=ROW"]),
            "mysql": ("mysql:8.4", 3306, {"MYSQL_ROOT_PASSWORD": PASSWORD, "MYSQL_DATABASE": "shop"}, ["--server-id=1"]),
            "postgres": ("postgres:16-alpine", 5432, {"POSTGRES_PASSWORD": PASSWORD, "POSTGRES_DB": "shop"}, ["-c", "wal_level=logical"]),
            "mongodb": ("mongo:7.0", self.port, {}, ["--replSet", "rs0", "--bind_ip_all", "--port", str(self.port)]),
        }[kind]
        if not log:
            args = {"mariadb": [], "mysql": ["--skip-log-bin"], "postgres": ["-c", "wal_level=minimal", "-c", "max_wal_senders=0"], "mongodb": args[2:]}[kind]
        self.name = start(image, self.port, inner, env, args)
        self.schema = "public" if kind == "postgres" else "shop"
        self.key = "_id" if kind == "mongodb" else "sku"
        if kind == "mongodb":
            until("mongod starts", lambda: self.run("1").returncode == 0)
            if log:
                self.do(f'rs.initiate({{_id: "rs0", members: [{{_id: 0, host: "127.0.0.1:{self.port}"}}]}})')
                until("a primary", lambda: self.run("quit(db.hello().isWritablePrimary ? 0 : 1)").returncode == 0)
            self.do(f"db.items.insertMany([...Array({ROWS}).keys()].map(i => ({{_id: 'sku' + i, name: 'n' + i}})))")
        else:
            until(f"{kind} starts", lambda: self.run("SELECT 1").returncode == 0, 90)
            self.do(SQL[kind][0])
            self.do("INSERT INTO items VALUES " + ",".join(f"('sku{i}', 'n{i}')" for i in range(ROWS)))

    def run(self, text: str) -> subprocess.CompletedProcess:
        client = {
            "mariadb": ["mariadb", "-h127.0.0.1", "-uroot", "-N", "-B", "shop", "-e"],
            "mysql": ["mysql", "-h127.0.0.1", "-uroot", "-N", "-B", "shop", "-e"],
            "postgres": ["psql", "-h127.0.0.1", "-Upostgres", "-v", "ON_ERROR_STOP=1", "-qAt", "-F", "\t", "shop", "-c"],
            "mongodb": ["mongosh", "--quiet", "--port", str(self.port), "shop", "--eval"],
        }[self.kind]
        env = {**os.environ, "MYSQL_PWD": PASSWORD, "PGPASSWORD": PASSWORD}
        return subprocess.run(["docker", "exec", "-e", "MYSQL_PWD", "-e", "PGPASSWORD", self.name, *client, text], env=env, capture_output=True, text=True)

    def do(self, text: str) -> str:
        done = self.run(text)
        assert done.returncode == 0, done.stderr
        return done.stdout

    def rows(self) -> dict:
        ask = "db.items.find().forEach(d => print(d._id + '\\t' + d.name))" if self.kind == "mongodb" else "SELECT sku, name FROM items"
        return dict(line.split("\t") for line in self.do(ask).splitlines())

    def change(self) -> None:
        """Deletes 50 rows, gives 50 others a new key and changes 50 more."""
        some = [[f"sku{i}" for i in range(start, start + 50)] for start in (0, 100, 200)]
        if self.kind == "mongodb":
            gone, moved, changed = map(json.dumps, some)
            self.do(f"db.items.deleteMany({{_id: {{$in: {gone}}}}}); const m = db.items.find({{_id: {{$in: {moved}}}}}).toArray();"
                    f"db.items.deleteMany({{_id: {{$in: {moved}}}}}); db.items.insertMany(m.map(d => ({{...d, _id: d._id + 'x'}})));"
                    f"db.items.updateMany({{_id: {{$in: {changed}}}}}, {{$set: {{name: 'changed'}}}})")
            return
        gone, moved, changed = (", ".join(f"'{k}'" for k in keys) for keys in some)
        self.do(f"DELETE FROM items WHERE sku IN ({gone}); UPDATE items SET sku = {SQL[self.kind][1]} WHERE sku IN ({moved});"
                f"UPDATE items SET name = 'changed' WHERE sku IN ({changed})")


class ControlPlane:
    """Answers what the worker asks for. `reload` is the last reload of the source that was asked for,
    `table_reloads` those of single tables, `choice` the columns to copy. `refuse` says why a column
    list has to wait for a decision, `told` is all that the worker reported."""

    def __init__(self, db: Database):
        self.reload, self.table_reloads, self.choice, self.stopped, self.schemas = None, [], None, [], []
        self.schema, schemas = db.schema, self.schemas
        self.refuse, self.told, self.outbox = None, [], None
        user = {"postgres": "postgres", "mongodb": ""}.get(db.kind, "root")
        source = {"source_id": str(uuid.uuid4()), "connector_type": db.kind, "host": "127.0.0.1", "port": db.port, "database_name": "shop", "username": user,
                  "password": PASSWORD if user else "", "bank_id": "b", "tenant_id": "t", "first_load": True, "assigned_tables": [{"schema_name": db.schema, "table_name": "items"}]}
        route = {"connection_id": CONNECTION, "dest_connector_type": "postgresql", "dest_schema": "copy", "dest_table": "items", "primary_key": db.key, "primary_keys": [db.key]}
        plane, self.source = self, source

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def answer(self, body, code=200):
                data = json.dumps(body).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                path = self.path.split("?")[0]
                if "/table-schemas/" in path and path.rsplit("/", 1)[1].isdigit():
                    return self.answer({"schema_id": int(path.rsplit("/", 1)[1]), "columns": schemas[int(path.rsplit("/", 1)[1]) - 1]})
                self.answer([{**source, "reload": plane.reload, "table_reloads": plane.table_reloads}] if path.endswith("/sources") else [{**route, "column_choice": plane.choice, "outbox": plane.outbox}] if "/transform-route/" in path else None if path.endswith("/latest") else [])

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                if self.path.endswith("/capture-status") and body["status"] == "stopped":
                    plane.stopped.append(body["reason"])
                plane.told.append((self.path, body))
                if self.path.endswith("/outbox-tables"):
                    return self.answer({"table": "events_" + body["value"], "full": False})
                if self.path.endswith("/table-schemas"):
                    if plane.refuse and (reason := plane.refuse(body["columns"])):
                        return self.answer({"detail": reason}, 423)
                    if body["columns"] not in schemas:
                        schemas.append(body["columns"])
                    return self.answer({"schema_id": schemas.index(body["columns"]) + 1, "columns": body["columns"]})
                self.answer({})

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()


class Copy:
    """What a destination holds after reading the stream (contract/README.md)."""

    def __init__(self, port: int, key: str, value: str = "name"):
        self.redis, self.key, self.value, self.at = redis.Redis(port=port, decode_responses=True), key, value, "0"
        self.rows, self.changed, self.begins, self.epochs, self.loads, self.loaded_rows = {}, set(), [], set(), 0, 0

    def read(self) -> dict:
        for entry, fields in self.redis.xrange(STREAM, min="(" + self.at if self.at != "0" else "-"):
            self.at, message = entry, json.loads(fields["task"])
            self.epochs.add(message["epoch"])
            if message["type"] == "snapshot_begin":
                self.begins.append(message["reload"])
                self.changed.clear()
            self.loads += message["type"] == "snapshot_complete"
            for event in message["events"]:
                key = event["pk"][self.key]
                self.loaded_rows += message["snapshot"]
                if not message["snapshot"]:
                    self.changed.add(key)
                elif key in self.changed:
                    continue
                if event["op"] == "DELETE":
                    self.rows.pop(key, None)
                else:
                    self.rows[key] = event["after"][self.value]
        return self.rows


@pytest.fixture
def start():
    names = []

    def run(image, port, inner, env, args) -> str:
        names.append("reload-test-" + secrets.token_hex(4))
        flags = [f for k in env for f in ("-e", k)]  # values through the environment, not the command line
        subprocess.run(["docker", "run", "-d", "--name", names[-1], "-m", "700m", "-p", f"127.0.0.1:{port}:{inner}", *flags, image, *args],
                       env={**os.environ, **env}, check=True, capture_output=True)
        return names[-1]

    yield run
    for name in names:
        subprocess.run(["docker", "rm", "-fv", name], capture_output=True)


@pytest.mark.parametrize("kind", ["mariadb", "mysql", "postgres", "mongodb-oplog", "mongodb-stream"])
def test_deletes_and_new_keys_survive_a_reload(kind, start, tmp_path):
    kind, _, mode = kind.partition("-")
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    db = Database(kind, start)
    plane, copy = ControlPlane(db), Copy(port, db.key)
    env = {**os.environ, "CONTROL_PLANE_URL": f"http://127.0.0.1:{plane.server.server_port}", "WORKER_TOKEN": "test", "WORKER_ID": "w", "REDIS_URL": f"redis://127.0.0.1:{port}/0",
           "CDC_EVENT_FORMAT": "2", "MONGO_CDC_MODE": mode, "POSTGRES_CDC": "1", "HTTP_PORT": str(free_port()),
           "CHECKPOINT_DB_PATH": str(tmp_path / "checkpoints.db"), "FALLBACK_DB_PATH": str(tmp_path / "fallback.db")}
    log = open(tmp_path / "worker.log", "w")

    def worker():
        return subprocess.Popen([str(WORKER)], env=env, stdout=log, stderr=subprocess.STDOUT)

    def loaded(times: int) -> bool:
        assert not plane.stopped, plane.stopped
        copy.read()
        return copy.loads == times

    running = worker()
    try:
        until("the first load", lambda: loaded(1))
        assert copy.rows == db.rows() and len(copy.rows) == ROWS

        running.kill()
        running.wait()
        db.change()
        plane.reload = str(uuid.uuid4())
        running = worker()
        until("the reload", lambda: loaded(2))
        until("the copy is equal", lambda: copy.read() == db.rows(), 20)
        assert len(copy.rows) == ROWS - 50
        assert copy.begins == [False, True], "only the second load is a reload"
        assert copy.epochs == {1}, "the log was still there, so the source must not start over"
    finally:
        running.kill()
        running.wait()
        plane.server.shutdown()
        log.close()
