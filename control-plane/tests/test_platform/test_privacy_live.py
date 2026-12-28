"""One erasure through everything that really runs: this control plane over HTTP, the connect service, Redis and real stores.

PRIVACY_LIVE_TEST={"connect": "<path of the built connect service>", "stores": [{"kind": "clickhouse", "settings": {…}, "look": "http://user:password@127.0.0.1:8123"},
 {"kind": "postgres", "settings": {"host": …, "port": …, "username": …, "password": …, "database_name": …}, "look": "postgresql://…"},
 {"kind": "qdrant", "settings": {"url": …}, "look": "http://127.0.0.1:6333"}, {"kind": "pgvector", "settings": {…}, "look": "postgresql://…"}]}
It also needs PLATFORM_TEST_DATABASE_URL and PLATFORM_TEST_REDIS_URL. The table live_erase.people of each store is replaced.
"python" may name another interpreter for the writer of PostgreSQL destinations: it needs the packages of transform-worker/requirements.txt.
"""
import hashlib
import json
import os
import re
import subprocess
import sys
import threading
import time
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace

import httpx
import pytest
from sqlalchemy import create_engine, text
from sqlalchemy.orm import sessionmaker

LIVE = json.loads(os.getenv("PRIVACY_LIVE_TEST") or "null")
pytestmark = pytest.mark.skipif(not LIVE or not os.getenv("PLATFORM_TEST_REDIS_URL"), reason="PRIVACY_LIVE_TEST is not set")
ANNA, BERT, SCHEMA = "Anna.Live@Example.test", "bert.live@example.test", "live_erase"


class Embeds(BaseHTTPRequestHandler):
    def do_POST(self):
        asked = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        data = [{"index": i, "embedding": [b / 255 + 0.01 for b in hashlib.sha256(t.encode()).digest()[:8]]} for i, t in enumerate(asked["input"])]
        body = json.dumps({"data": data}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


# The writer of PostgreSQL destinations as its worker runs it, without the worker's other parts.
WRITER = """
import os, sys, threading, time
sys.path.insert(0, sys.argv[1])
import redis
from postgres_events import ControlPlane, Delivery
r = redis.Redis.from_url(os.environ["REDIS_URL"], decode_responses=True)
cp, deliveries = ControlPlane(os.environ["CONTROL_PLANE_URL"], os.environ["WORKER_SHARED_SECRET"], "live"), {}
while True:
    for conn in r.smembers("fusion:transforms:active_connections"):
        d = deliveries.setdefault(conn, None) or Delivery(conn, r, cp, None, None)
        deliveries[conn] = d
        if time.monotonic() >= d.not_before:
            d.run(lambda: False)
    time.sleep(0.3)
"""


class Store:
    """Looks into a store without our own code, and restores an older copy as an administrator would."""

    def __init__(self, kind, at):
        self.kind, self.at, self.saved = kind, at, []
        self.http = httpx.Client(base_url=at, timeout=30) if at.startswith("http") else None
        self.sql = None if self.http else create_engine(at, isolation_level="AUTOCOMMIT")

    def ask(self, query):
        if self.sql is None:
            return self.http.post("/", content=query).raise_for_status().text
        with self.sql.connect() as c:
            done = c.exec_driver_sql(query)
            return "\n".join(str(r[0]) for r in done) if done.returns_rows else ""

    def names(self):
        if self.kind == "qdrant":
            return [c["name"] for c in self.http.get("/collections").json()["result"]["collections"] if c["name"].startswith(SCHEMA)]
        if self.kind == "clickhouse":
            return self.ask(f"SELECT name FROM system.tables WHERE database = '{SCHEMA}' AND engine LIKE '%MergeTree%' AND name NOT LIKE '%_saved'").split()
        return self.ask(f"SELECT tablename FROM pg_tables WHERE schemaname = '{SCHEMA}' AND tablename NOT LIKE '%%_saved'").split()

    def everything(self):
        if self.kind == "qdrant":
            return "\n".join(self.http.post(f"/collections/{n}/points/scroll", json={"limit": 1000, "with_payload": True}).text for n in self.names())
        if self.kind == "clickhouse":
            return "\n".join(self.ask(f"SELECT * FROM {SCHEMA}.`{n}` FORMAT JSONEachRow") for n in self.names())
        return "\n".join(self.ask(f'SELECT t::text FROM {SCHEMA}."{n}" t') for n in self.names())

    def clear(self):
        if self.kind == "qdrant":
            for n in self.names():
                self.http.delete(f"/collections/{n}").raise_for_status()
        elif self.kind == "clickhouse":
            self.ask(f"DROP DATABASE IF EXISTS {SCHEMA} SYNC")
        else:
            self.ask(f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE")

    def save(self):
        for n in self.names():
            if self.kind == "qdrant":
                made = self.http.post(f"/collections/{n}/snapshots?wait=true").raise_for_status().json()["result"]["name"]
                self.saved.append((n, made))
            elif self.kind == "clickhouse":
                self.ask(f"CREATE TABLE {SCHEMA}.`{n}_saved` ENGINE = MergeTree ORDER BY tuple() AS SELECT * FROM {SCHEMA}.`{n}`")
            else:
                self.ask(f'CREATE TABLE {SCHEMA}."{n}_saved" AS SELECT * FROM {SCHEMA}."{n}"')

    def restore(self):
        for n, made in self.saved:
            snapshot = self.http.get(f"/collections/{n}/snapshots/{made}").raise_for_status().content
            self.http.post(f"/collections/{n}/snapshots/upload?wait=true&priority=snapshot", files={"snapshot": snapshot}).raise_for_status()
        for n in [] if self.kind == "qdrant" else self.names():
            if self.kind == "clickhouse":
                self.ask(f"TRUNCATE TABLE {SCHEMA}.`{n}` SYNC")
                self.ask(f"INSERT INTO {SCHEMA}.`{n}` SELECT * FROM {SCHEMA}.`{n}_saved`")
            else:
                self.ask(f'TRUNCATE {SCHEMA}."{n}"')
                cols = ", ".join(f'"{c}"' for c in self.ask(
                    f"SELECT attname FROM pg_attribute WHERE attrelid = '{SCHEMA}.\"{n}\"'::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = ''").split("\n"))
                self.ask(f'INSERT INTO {SCHEMA}."{n}" ({cols}) SELECT {cols} FROM {SCHEMA}."{n}_saved"')


def until(true, what, seconds=60, every=0.5):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if found := true():
            return found
        time.sleep(every)
    pytest.fail(f"waited {seconds} seconds until {what}")


@pytest.fixture
def own_engine():
    """A database of its own: this test commits, and the other tests of the session must not see its rows."""
    from tests.test_platform.conftest import a_database

    with a_database() as made:
        yield made


@pytest.fixture
def running(own_engine, monkeypatch, tmp_path):
    import redis
    import uvicorn

    from app.api.platform import deps
    from app.auth.dependencies import CurrentUser, get_current_user
    from app.config import settings
    from app.database import get_db
    from app.main import app
    from app.models.platform import ModuleSetting
    from app.services.platform import privacy_erasure
    from tests.test_platform.conftest import World

    url, secret = os.environ["PLATFORM_TEST_REDIS_URL"], "live-" + os.urandom(16).hex()
    monkeypatch.setattr(settings, "WORKER_SHARED_SECRET", secret)
    monkeypatch.setattr(settings, "REDIS_URL", url)
    monkeypatch.setattr(privacy_erasure, "ERASE_AFTER", timedelta(seconds=5))  # 3 minutes otherwise
    rdb = redis.Redis.from_url(url, decode_responses=True)
    rdb.flushdb()
    make = sessionmaker(bind=own_engine)
    db = make()
    world = World(db)
    world.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=world.bank))
    people = {"asks": world.user, "approves": world.approver}

    def session():
        s = make()
        try:
            yield s
        finally:
            s.close()

    from fastapi import Request

    def who(request: Request):
        return CurrentUser(user_id=people[request.headers["x-test-user"]], username="t", email="t@example.test", bank_id=world.bank,
                           sub_tenant_id=None, is_superuser=True, roles=[], permissions=[])

    app.dependency_overrides.update({get_db: session, get_current_user: who})
    assert deps.worker_token not in app.dependency_overrides  # the service signs in as it does in production
    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=0, log_level="warning", lifespan="off"))
    threading.Thread(target=server.run, daemon=True).start()
    until(lambda: server.started, "the control plane listens", 20, 0.1)
    base = f"http://127.0.0.1:{server.servers[0].sockets[0].getsockname()[1]}"
    embeds = ThreadingHTTPServer(("127.0.0.1", 0), Embeds)
    threading.Thread(target=embeds.serve_forever, daemon=True).start()
    log = open(tmp_path / "connect.log", "w+")
    service = subprocess.Popen([LIVE["connect"]], stdout=log, stderr=subprocess.STDOUT, env={
        "PATH": os.environ["PATH"], "HOME": str(tmp_path), "CONNECT_ROLE": "write", "WORKER_SHARED_SECRET": secret, "REDIS_URL": url,
        "CONTROL_PLANE_URL": base, "CONNECT_LISTEN": "127.0.0.1:0", "PERSON_HASH_KEY": os.environ["PERSON_HASH_KEY"], "CONNECT_BATCH_WAIT_MS": "100",
        "ALLOWED_INTERNAL_HOSTS": "127.0.0.1"})  # its stores are on this machine

    transforms = os.path.abspath(os.path.join(os.path.dirname(__file__), "../../../transform-worker"))
    writer = subprocess.Popen([LIVE.get("python", sys.executable), "-c", WRITER, transforms], stdout=log, stderr=subprocess.STDOUT, env={
        **os.environ, "WORKER_SHARED_SECRET": secret, "REDIS_URL": url, "CONTROL_PLANE_URL": base})

    def call(user, method, path, body=None):
        r = httpx.request(method, f"{base}/api/v1{path}", json=body, headers={"x-test-user": user}, timeout=60)
        assert r.status_code < 300, f"{path}: {r.status_code} {r.text}"
        return r.json()

    def rounds():
        httpx.post(f"{base}/api/v1/internal/privacy/advance", headers={"X-Worker-Token": secret}, timeout=60).raise_for_status()
    yield SimpleNamespace(call=call, rounds=rounds, world=world, db=db, rdb=rdb, log=lambda: (tmp_path / "connect.log").read_text(),
                          embeds=f"http://127.0.0.1:{embeds.server_port}/v1", base=base)
    writer.kill()
    service.terminate()
    service.wait(30)
    server.should_exit = True
    embeds.shutdown()
    app.dependency_overrides.clear()
    db.close()


def test_a_person_leaves_every_store_and_stays_out(running):
    from app.services.platform import connect_settings
    from app.utils.crypto import encrypt_secret
    r, w = running, running.world
    stores, conns = {}, {}
    for s in LIVE["stores"]:
        store = stores[s["kind"]] = Store(s["kind"], s["look"])
        store.clear()
        given = dict(s["settings"])
        if s["kind"] in ("qdrant", "pgvector"):
            given |= {"embed_url": r.embeds, "embed_model": "m", "embed_dimensions": 8, "rights": "everyone", "allow_http": True, "text_columns": "bio"}
        sealed = {k: connect_settings.SEALED + encrypt_secret(v) if k in ("password", "api_key") and v else v for k, v in given.items()}
        config = given if s["kind"] == "postgres" else {"connect": sealed}
        conn = conns[s["kind"]] = w.connect(w.destination(s["kind"], config), schema=SCHEMA)
        schema_id = w.add(_columns(w, conn)).schema_id
        conn.live_schema_id = schema_id
    w.person_key("mail", ref=f"{SCHEMA}.people")
    r.db.commit()

    pos = iter(range(1, 1000))

    def send(kind, *rows, table="People"):
        conn = conns[kind]
        lane = "transforms" if kind == "postgres" else "connect"
        r.rdb.xadd(f"fusion:{lane}:stream:{conn.connection_id}", {"task": json.dumps({
            "format": 2, "type": "cdc_transform", "connection_id": str(conn.connection_id), "source_schema": "src", "source_table": "People",
            "dest_schema": SCHEMA, "dest_table": table, "primary_keys": ["id"], "schema_id": conn.live_schema_id, "epoch": 1, "safe_pos": [1, 0, 0],
            "snapshot": False, "transform_steps": [], "dest_connector_type": kind,
            "events": [{"op": "INSERT", "pk": {"id": i}, "pos": [next(pos), 0, 0], "ts": 1, "after": {"id": i, "mail": mail, "bio": bio}} for i, mail, bio in rows]})})
        r.rdb.sadd(f"fusion:{lane}:active_connections", str(conn.connection_id))

    def holds(kind, word):
        return word.lower() in stores[kind].everything().lower()

    for kind in stores:
        send(kind, (1, ANNA, "Loves the sea. annamarker"), (2, BERT, "Climbs. bertmarker"), (3, ANNA.lower(), "Sings. annamarker"))
    for kind in stores:
        until(lambda: holds(kind, "bertmarker") and holds(kind, "annamarker"), f"{kind} has the rows; the service says: {r.log()[-3000:]}")
        stores[kind].save()

    asked = r.call("asks", "POST", "/privacy/erasures", {"person": ANNA, "reason": "ticket 1", "law": "gdpr"})
    one = f"/privacy/erasures/{asked['erasure_request_id']}"
    r.call("approves", "POST", f"{one}/approve")

    def closed(path, done=("completed", "failed")):
        r.rounds()
        now = r.call("asks", "GET", path)
        now = next(x for x in now if x["status"]) if isinstance(now, list) else now
        return now if now["status"] in done else None
    end = until(lambda: closed(one), "the erasure is over", 120, 1)
    assert end["status"] == "completed", (end, r.log()[-3000:])
    assert len(end["tables"]) == len(stores) and all(t["rows"] >= 1 and t["status"] == "verified" for t in end["tables"]), end
    for kind in stores:
        assert not holds(kind, "annamarker") and not holds(kind, ANNA) and holds(kind, "bertmarker"), kind

    # Later changes and loads do not bring the person back, and others still arrive.
    for kind in stores:
        send(kind, (4, f" {ANNA} ", "Back again. annamarker"), (5, "carl@example.test", "New. carlmarker"))
    for kind in stores:
        until(lambda: holds(kind, "carlmarker"), f"{kind} has the later rows")
        assert not holds(kind, "annamarker"), kind

    # An administrator restores a backup from before the erasure. Only the hash of the person is left by now.
    for kind, store in stores.items():
        store.restore()
        assert holds(kind, "annamarker"), kind
    r.call("asks", "POST", "/privacy/erase-again", {"reason": "restored", "table_ref": f"{SCHEMA}.people"})
    run = r.call("asks", "GET", "/privacy/erase-again")[0]
    r.call("approves", "POST", f"/privacy/erase-again/{run['erase_again_run_id']}/approve")
    end = until(lambda: closed("/privacy/erase-again"), "everyone is erased again", 120, 1)
    assert end["status"] == "completed", (end, r.log()[-3000:])
    for kind in stores:
        assert not holds(kind, "annamarker") and holds(kind, "bertmarker"), kind

    # The target gets another name. The person stays out of it from the first row on, also without a person key there.
    from app.models.connection import Stream
    for conn in conns.values():
        r.db.query(Stream).filter_by(connection_id=conn.connection_id).one().destination_table_name = "Renamed"
    r.db.commit()
    for kind in stores:
        send(kind, (6, ANNA, "Under a new name. annamarker"), (7, BERT, "Moved. bertmarker"), (8, "dora@example.test", "Later. doramarker"), table="Renamed")
    for kind in stores:
        until(lambda: holds(kind, "doramarker"), f"{kind} has the rows of the new name; the service says: {r.log()[-3000:]}")
        assert not holds(kind, "annamarker"), kind

    # The connections are deleted, but both copies are still there. Somebody else is erased from all of them.
    w.person_key("mail", ref=f"{SCHEMA}.renamed")
    for conn in conns.values():
        conn.is_deleted, conn.status = True, "inactive"
    r.db.commit()
    asked = r.call("asks", "POST", "/privacy/erasures", {"person": BERT, "reason": "ticket 2", "law": "gdpr"})
    two = f"/privacy/erasures/{asked['erasure_request_id']}"
    r.call("approves", "POST", f"{two}/approve")
    end = until(lambda: closed(two), "the second erasure is over", 120, 1)
    assert end["status"] == "completed" and not end["not_covered"], (end, r.log()[-3000:])
    assert {t["table_ref"] for t in end["tables"]} == {f"{SCHEMA}.people", f"{SCHEMA}.renamed"} and len(end["tables"]) == 2 * len(stores)
    for kind in stores:
        assert not holds(kind, "bertmarker") and holds(kind, "doramarker"), kind

    proof = r.call("asks", "GET", f"{one}/certificate")
    checked = r.call("asks", "POST", "/public/certificates/check", proof)
    assert checked["valid"], checked
    said = r.log() + json.dumps(proof) + json.dumps(r.call("asks", "GET", one))
    assert not re.search("anna", said, re.I)
    with r.db.get_bind().connect() as c:
        for table in ("platform_jobs", "platform_evidence", "erasure_requests"):
            if c.execute(text("SELECT to_regclass(:t)"), {"t": table}).scalar():
                assert not c.execute(text(f"SELECT count(*) FROM {table} t WHERE t::text ILIKE '%anna%'")).scalar(), table


def _columns(world, conn):
    import uuid

    from app.models.platform import TableSchema
    return TableSchema(connection_id=conn.connection_id, source_schema="src", source_table="People", fingerprint=uuid.uuid4().hex, primary_keys=["id"],
                       columns=[{"name": "id", "type": "long"}, {"name": "mail", "type": "string"}, {"name": "bio", "type": "string"}], bank_id=world.bank)
