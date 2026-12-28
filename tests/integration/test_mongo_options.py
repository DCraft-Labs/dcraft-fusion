"""The options of a MongoDB source against a replica set of two members: the first host is dead and
the set is found through the extra one, documents are read from the secondary, and a new primary
in the middle costs nothing.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_mongo_options.py --noconftest
"""
from __future__ import annotations

import secrets
import subprocess

import pytest

from test_copy_once import worker
from test_reload_keeps_deletes import ROWS, ControlPlane, Copy, Database, free_port, pytestmark, start, until  # noqa: F401


class ReplicaSet(Database):
    kind, schema, key = "mongodb", "shop", "_id"

    def __init__(self):
        self.ports, self.port, self.name = [free_port(), free_port()], 0, "reload-test-" + secrets.token_hex(4)
        begin = "mkdir /data/a /data/b; " + " ".join(
            f"mongod --replSet rs0 --bind_ip_all --port {p} --dbpath /data/{d} --wiredTigerCacheSizeGB 0.25 > /dev/null {'&' if d == 'a' else ''}" for p, d in zip(self.ports, "ab"))
        ports = [x for p in self.ports for x in ("-p", f"127.0.0.1:{p}:{p}")]
        subprocess.run(["docker", "run", "-d", "--name", self.name, "-m", "1g", *ports, "mongo:7.0", "sh", "-c", begin], check=True, capture_output=True)

    def fill(self):
        for self.port in self.ports:
            until("mongod starts", lambda: self.run("1").returncode == 0)
        self.port = self.ports[0]
        members = ", ".join(f'{{_id: {i}, host: "127.0.0.1:{p}", priority: {1 - i}}}' for i, p in enumerate(self.ports))
        self.do(f'rs.initiate({{_id: "rs0", members: [{members}]}})')
        until("a primary", lambda: self.run("quit(db.hello().isWritablePrimary ? 0 : 1)").returncode == 0)
        self.do(f"db.items.insertMany([...Array({ROWS}).keys()].map(i => ({{_id: 'sku' + i, name: 'n' + i}})), {{writeConcern: {{w: 2}}}})")

    def on(self, port: int, text: str) -> str:
        self.port, before = port, self.port
        try:
            return self.do("db.getMongo().setReadPref('secondaryPreferred'); " + text).strip()
        finally:
            self.port = before


@pytest.fixture
def db():
    made = ReplicaSet()
    try:
        made.fill()
        yield made
    finally:
        subprocess.run(["docker", "rm", "-fv", made.name], capture_output=True)


READS = "print(db.system.profile.countDocuments({ns: 'shop.items', op: {$in: ['query', 'getmore']}, appName: 'copy-of-shop'}))"


@pytest.mark.parametrize("mode", ["oplog", "stream"])
def test_the_options_are_used(mode, db, start, tmp_path):  # noqa: F811
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    plane, copy = ControlPlane(db), Copy(port, "_id")
    first, second = db.ports
    plane.source.update(port=free_port(), mongo={"replica_set": "rs0", "extra_hosts": f"127.0.0.1:{second}", "read_preference": "secondary", "uri_params": "appName=copy-of-shop&serverSelectionTimeoutMS=5000"})
    for p in db.ports:
        db.on(p, "db.setProfilingLevel(2)")

    with worker(plane, port, mode, tmp_path):
        until("the first load", lambda: copy.read() and copy.loads == 1)
        assert copy.rows == db.rows() and len(copy.rows) == ROWS
        assert int(db.on(second, READS)) > 0 and int(db.on(first, READS)) == 0, "the rows come from the secondary"

        db.change()
        until("the changes", lambda: copy.read() == db.rows(), 30)

        db.do("cfg = rs.conf(); cfg.members[0].priority = 0.5; cfg.members[1].priority = 2; rs.reconfig(cfg)")
        db.port = second
        until("the other member is the primary", lambda: db.run("quit(db.hello().isWritablePrimary ? 0 : 1)").returncode == 0)
        db.do("db.items.insertOne({_id: 'new', name: 'live'}); db.items.updateOne({_id: 'sku300'}, {$set: {name: 'again'}})")
        until("the changes after that", lambda: copy.read() == db.rows() and copy.rows["new"] == "live", 60)
        assert copy.begins == [False] and copy.epochs == {1} and not plane.stopped


def test_the_wrong_set_is_not_read(db, start, tmp_path, monkeypatch):  # noqa: F811
    monkeypatch.setenv("SOURCE_FAILING_ALERT_SECONDS", "3")
    monkeypatch.setenv("SOURCE_RETRY_BACKOFF_MAX_SECONDS", "2")
    port = free_port()
    start("redis:7-alpine", port, 6379, {}, [])
    db.port = db.ports[0]
    plane, copy = ControlPlane(db), Copy(port, "_id")
    plane.source["mongo"] = {"replica_set": "another", "uri_params": "serverSelectionTimeoutMS=2000"}
    with worker(plane, port, "oplog", tmp_path):
        reason = until("the reason", lambda: [b.get("reason") for path, b in plane.told if path.endswith("/capture-status") and b.get("reason")], 40)
        assert "another" in reason[0] or "set" in reason[0].lower(), reason
        assert copy.read() == {}
