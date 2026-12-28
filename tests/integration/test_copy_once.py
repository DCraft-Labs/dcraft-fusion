"""Copying a source once needs no log on its server, and the next copy brings what is there then.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_copy_once.py --noconftest -k mariadb
"""
from __future__ import annotations

import json
import os
import subprocess
import uuid
from contextlib import contextmanager

import pytest

from test_reload_keeps_deletes import CONNECTION, ROWS, STREAM, WORKER, ControlPlane, Copy, Database, free_port, pytestmark, start, until  # noqa: F401

KINDS = ["mariadb", "mysql", "postgres", "mongodb-oplog", "mongodb-stream"]


@contextmanager
def worker(plane, port, mode, tmp_path):
    env = {**os.environ, "CONTROL_PLANE_URL": f"http://127.0.0.1:{plane.server.server_port}", "WORKER_TOKEN": "test", "WORKER_ID": "w", "REDIS_URL": f"redis://127.0.0.1:{port}/0",
           "CDC_EVENT_FORMAT": "2", "MONGO_CDC_MODE": mode, "POSTGRES_CDC": "1", "HTTP_PORT": str(free_port()),
           "CHECKPOINT_DB_PATH": str(tmp_path / "checkpoints.db"), "FALLBACK_DB_PATH": str(tmp_path / "fallback.db")}
    with open(tmp_path / "worker.log", "w") as log:
        running = subprocess.Popen([str(WORKER)], env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            yield
        finally:
            running.kill()
            running.wait()
            plane.server.shutdown()


def begin(kind, start, log):  # noqa: F811
    kind, _, mode = kind.partition("-")
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    db = Database(kind, start, log)
    return db, ControlPlane(db), Copy(port, db.key), port, mode


def ask_again(plane, db):
    plane.table_reloads = [{"connection_id": CONNECTION, "schema_name": db.schema, "table_name": "items", "tag": str(uuid.uuid4()), "key_from": None, "key_to": None}]


def last_load(copy) -> dict:
    """The rows of the newest load, and nothing else."""
    rows = {}
    for _, fields in copy.redis.xrange(STREAM):
        message = json.loads(fields["task"])
        if message["type"] == "snapshot_begin":
            rows = {}
        rows.update({e["pk"][copy.key]: e["after"]["name"] for e in message["events"] if message["snapshot"]})
    return rows


@pytest.mark.parametrize("kind", KINDS)
def test_each_copy_has_what_the_source_has_then(kind, start, tmp_path):  # noqa: F811
    db, plane, copy, port, mode = begin(kind, start, log=False)
    plane.source["follow"] = False
    tables = plane.source["assigned_tables"]

    def loaded(times):
        assert not plane.stopped, plane.stopped
        copy.read()
        return copy.loads == times

    with worker(plane, port, mode, tmp_path):
        until("the first copy", lambda: loaded(1))
        assert last_load(copy) == db.rows() and len(copy.rows) == ROWS and copy.begins == [False]

        plane.source.update(assigned_tables=[], follow=True)  # completed: no connection is active
        until("the worker sees it", lambda: "nothing to read" in (tmp_path / "worker.log").read_text())
        db.change()
        plane.source.update(assigned_tables=tables, follow=False)
        ask_again(plane, db)
        until("the next copy", lambda: loaded(2))
        assert last_load(copy) == db.rows() and copy.begins == [False, True], "rows that are gone must leave the copy"
        assert len(copy.epochs) == 1


@pytest.mark.parametrize("kind", KINDS)
def test_only_changes_then_everything_then_once(kind, start, tmp_path):  # noqa: F811
    db, plane, copy, port, mode = begin(kind, start, log=True)
    plane.source["without_first_copy"] = [CONNECTION]
    log = tmp_path / "worker.log"
    reading = "reading the change stream" if mode == "stream" else "reader starting" if mode else "log from"

    with worker(plane, port, mode, tmp_path):
        until("the log is read", lambda: reading in log.read_text())
        db.change()
        moved_or_changed = {k: v for k, v in db.rows().items() if k.endswith("x") or v == "changed"}
        until("the changes", lambda: copy.read() == moved_or_changed)
        assert copy.loads == 0 and len(moved_or_changed) == 100
        assert not plane.stopped, plane.stopped

        plane.source["without_first_copy"] = []
        ask_again(plane, db)
        until("everything", lambda: copy.read() == db.rows() and copy.loads == 1, 90)
        assert copy.begins == [True]

        plane.source["follow"] = False
        until("a copy without the log", lambda: copy.read() and copy.loads == 2, 90)
        assert last_load(copy) == db.rows() and len(copy.epochs) == 2

        plane.source["follow"] = True
        until("a copy with the log", lambda: copy.read() and copy.loads == 3, 90)
        db.do("db.items.insertOne({_id: 'new', name: 'live'})" if db.kind == "mongodb" else "INSERT INTO items VALUES ('new', 'live')")
        until("a live change", lambda: copy.read().get("new") == "live")
        assert len(copy.epochs) == 3 and not plane.stopped
