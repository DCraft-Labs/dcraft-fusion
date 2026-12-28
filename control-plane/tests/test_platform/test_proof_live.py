"""Comparisons through everything that really runs: this control plane over HTTP, the connect service, lakeops, Redis and real databases.

PROOF_LIVE_TEST={"connect": "<built connect service>", "lakeops": "<built lakeops>",
 "source": {"kind": "oracle", "settings": {…}, "sql": ["docker", "exec", "-i", …], "schema": "APP", "quoted": true},
 "stores": [{"kind": "clickhouse", "settings": {…}, "look": "http://user:password@127.0.0.1:8123"}, {"kind": "postgres", "settings": {…}, "look": "postgresql://…"}]}
A store without "look" (iceberg, delta, qdrant, pgvector, …) is only compared, by test_changes_that_were_lost. Iceberg also needs "sink", the built lake writer.
"sql" is a command that runs the SQL it reads. A PostgreSQL source ("settings" as of a postgres destination) has no capture worker here: this file sends its rows.
It also needs PLATFORM_TEST_DATABASE_URL and PLATFORM_TEST_REDIS_URL. The table proof_people of the source and the schema live_proof of each store are replaced.
"""
import json
import os
import subprocess
import sys
import threading
import uuid
from contextlib import contextmanager
from http.server import ThreadingHTTPServer
from types import SimpleNamespace

import httpx
import pytest
from sqlalchemy import create_engine
from sqlalchemy.engine import make_url
from sqlalchemy.orm import sessionmaker

from tests.test_platform.test_privacy_live import WRITER, Embeds, Store, until

LIVE = json.loads(os.getenv("PROOF_LIVE_TEST") or "null")
pytestmark = pytest.mark.skipif(not LIVE or not os.getenv("PLATFORM_TEST_REDIS_URL"), reason="PROOF_LIVE_TEST is not set")
SCHEMA, ROWS = "live_proof", 300
COLUMNS = {
    "postgres": "id bigint primary key, mail varchar(100), amount numeric(12,2), at timestamptz, secret varchar(20)",
    "oracle": "ID NUMBER(18) PRIMARY KEY, MAIL VARCHAR2(100), AMOUNT NUMBER(12,2), AT TIMESTAMP(3), SECRET VARCHAR2(20)",
    "sqlserver": "id bigint not null primary key, mail nvarchar(100), amount decimal(12,2), at datetime2(3), secret nvarchar(20)",
}


class Origin:
    """The source table, changed by hand."""

    def __init__(self):
        s = LIVE["source"]
        self.kind, self.schema, self.upper = s["kind"], s["schema"], s["kind"] == "oracle"
        self.table = "PROOF_PEOPLE" if self.upper else "proof_people"
        self.engine = None if s.get("sql") else create_engine(s["look"], isolation_level="AUTOCOMMIT")

    def name(self, column):
        return column.upper() if self.upper else column

    def do(self, *statements):
        if self.engine is not None:
            with self.engine.connect() as c:
                for one in statements:
                    c.exec_driver_sql(one)
            return
        head, end = {"oracle": ("WHENEVER SQLERROR EXIT FAILURE\nSET DEFINE OFF\n" + LIVE["source"].get("first", "") + "\n", "COMMIT;\nEXIT;\n"),
                     "sqlserver": (LIVE["source"].get("first", "") + "\nGO\n", "GO\n")}[self.kind]
        done = subprocess.run(LIVE["source"]["sql"], input=head + "".join(f"{s};\n" for s in statements) + end, text=True, capture_output=True, timeout=120)
        assert done.returncode == 0 and "Msg " not in done.stdout, done.stdout[-1500:] + done.stderr[-1500:]

    def make(self):
        t = f"{self.schema}.{self.table}"
        if self.kind == "oracle":
            self.do(f"BEGIN EXECUTE IMMEDIATE 'DROP TABLE {t} PURGE'; EXCEPTION WHEN OTHERS THEN IF SQLCODE <> -942 THEN RAISE; END IF; END;\n/\nSELECT 1 FROM DUAL",
                    f"CREATE TABLE {t} ({COLUMNS[self.kind]})", f"ALTER TABLE {t} ADD SUPPLEMENTAL LOG DATA (PRIMARY KEY) COLUMNS",
                    f"GRANT SELECT, FLASHBACK ON {t} TO {LIVE['source']['settings']['username']}")
        else:
            if self.kind == "sqlserver":  # its change table outlives the table
                self.do(f"IF EXISTS (SELECT 1 FROM sys.tables WHERE object_id = OBJECT_ID('{t}') AND is_tracked_by_cdc = 1) EXEC sys.sp_cdc_disable_table "
                        f"@source_schema = N'{self.schema}', @source_name = N'{self.table}', @capture_instance = N'all'")
            self.do(f"DROP TABLE IF EXISTS {t}", f"CREATE TABLE {t} ({COLUMNS[self.kind]})")
        if self.kind == "sqlserver":
            self.do(f"EXEC sys.sp_cdc_enable_table @source_schema = N'{self.schema}', @source_name = N'{self.table}', @role_name = NULL")
            self.do("IF OBJECT_ID('dbo.busy') IS NULL BEGIN CREATE TABLE dbo.busy (id int IDENTITY PRIMARY KEY); "
                    "EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'busy', @role_name = NULL END")
        self.do(*(self.insert(i) for i in range(1, ROWS + 1)))

    def insert(self, i, days=100):
        at = {"postgres": f"now() - interval '{days} days'", "oracle": f"SYSTIMESTAMP AT TIME ZONE 'UTC' - INTERVAL '{days}' DAY(3)",
              "sqlserver": f"DATEADD(day, -{days}, SYSUTCDATETIME())"}[self.kind]
        return f"INSERT INTO {self.schema}.{self.table} VALUES ({i}, 'p{i}@example.test', {i}.25, {at}, 'secret{i}')"

    def busy(self):
        """SQL Server shows how far it is only with the next change, or every five minutes. A database in use has changes."""
        if self.kind == "sqlserver":
            self.do("INSERT INTO dbo.busy DEFAULT VALUES")

    def change(self, sql):
        self.do(sql.replace("TABLE", f"{self.schema}.{self.table}"))


@pytest.fixture
def migrated():
    """A database as an installation has it: the migrations made it, not the models."""
    server, name = create_engine(os.environ["PLATFORM_TEST_DATABASE_URL"], isolation_level="AUTOCOMMIT"), f"test_{uuid.uuid4().hex[:12]}"
    at = make_url(os.environ["PLATFORM_TEST_DATABASE_URL"]).set(database=name)
    with server.connect() as c:
        c.exec_driver_sql(f"CREATE DATABASE {name}")
    made = create_engine(at)
    try:
        root = os.path.abspath(os.path.join(os.path.dirname(__file__), "../../.."))
        done = subprocess.run([sys.executable, "-m", "alembic", "upgrade", "head"], cwd=root, capture_output=True, text=True, timeout=120,
                              env={**os.environ, "DATABASE_URL": at.render_as_string(hide_password=False)})
        assert done.returncode == 0, done.stderr[-2000:]
        yield made
    finally:
        made.dispose()
        with server.connect() as c:
            c.exec_driver_sql(f"DROP DATABASE {name} WITH (FORCE)")


@pytest.fixture
def running(migrated, monkeypatch, tmp_path):
    import redis
    import uvicorn
    from fastapi import Request

    from app.api.platform import deps
    from app.auth.dependencies import CurrentUser, get_current_user
    from app.config import settings
    from app.database import get_db
    from app.main import app
    from app.models.platform import ModuleSetting
    from tests.test_platform.conftest import World

    url, secret = os.environ["PLATFORM_TEST_REDIS_URL"], "live-" + os.urandom(16).hex()
    monkeypatch.setattr(settings, "WORKER_SHARED_SECRET", secret)
    monkeypatch.setattr(settings, "REDIS_URL", url)
    rdb = redis.Redis.from_url(url, decode_responses=True)
    rdb.flushdb()
    make = sessionmaker(bind=migrated)
    db = make()
    world = World(db)
    world.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=world.bank))
    db.commit()

    def session():
        s = make()
        try:
            yield s
        finally:
            s.close()

    def who(request: Request):
        return CurrentUser(user_id=world.user, username="t", email="t@example.test", bank_id=world.bank, sub_tenant_id=None, is_superuser=True, roles=[], permissions=[])

    app.dependency_overrides.update({get_db: session, get_current_user: who})
    assert deps.worker_token not in app.dependency_overrides
    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=0, log_level="warning", lifespan="off", timeout_keep_alive=120))
    threading.Thread(target=server.run, daemon=True).start()
    until(lambda: server.started, "the control plane listens", 20, 0.1)
    base = f"http://127.0.0.1:{server.servers[0].sockets[0].getsockname()[1]}"
    log = open(tmp_path / "services.log", "w+")
    env = {"PATH": os.environ["PATH"], "HOME": str(tmp_path), "WORKER_SHARED_SECRET": secret, "REDIS_URL": url, "CONTROL_PLANE_URL": base,
           "CONNECT_LISTEN": "127.0.0.1:0", "PERSON_HASH_KEY": os.environ["PERSON_HASH_KEY"], "CONNECT_BATCH_WAIT_MS": "100", **LIVE.get("env", {})}
    transforms = os.path.abspath(os.path.join(os.path.dirname(__file__), "../../../transform-worker"))
    services = [subprocess.Popen([LIVE["connect"]], stdout=log, stderr=subprocess.STDOUT, env=env),
                subprocess.Popen([LIVE["lakeops"]], stdout=log, stderr=subprocess.STDOUT, env=env),
                subprocess.Popen([LIVE.get("python", sys.executable), "-c", WRITER, transforms], stdout=log, stderr=subprocess.STDOUT, env={**os.environ, **env})]
    if LIVE.get("sink"):
        services.append(subprocess.Popen([LIVE["sink"]], stdout=log, stderr=subprocess.STDOUT, env={
            **env, "STREAM_PREFIX": "fusion:sink:stream:", "ACTIVE_SET": "fusion:sink:active_connections"}))
    embeds = ThreadingHTTPServer(("127.0.0.1", 0), Embeds)
    threading.Thread(target=embeds.serve_forever, daemon=True).start()

    def call(method, path, body=None, status=None):
        r = httpx.request(method, f"{base}/api/v1{path}", json=body, timeout=60)
        assert r.status_code == status if status else r.status_code < 300, f"{path}: {r.status_code} {r.text}"
        return r.json() if r.content else None

    yield SimpleNamespace(call=call, world=world, db=db, rdb=rdb, embeds=f"http://127.0.0.1:{embeds.server_port}/v1", log=lambda: (tmp_path / "services.log").read_text())
    for s in services:
        s.terminate()
    for s in services:
        s.wait(30)
    embeds.shutdown()
    server.should_exit = True
    app.dependency_overrides.clear()
    db.close()


class Path:
    """One source and its copy in every store."""

    def __init__(self, running, chosen=None, seen=True):
        from app.models.capture_choices import CaptureColumns
        from app.models.connection import Connection, Stream
        from app.models.source_destination import Source
        from app.services.platform import connect_settings
        from app.utils.crypto import encrypt_secret
        self.r, self.w, self.origin, self.stores, self.conns, self.pos = running, running.world, Origin(), {}, {}, 0
        s = LIVE["source"]
        self.pushed = s["kind"] == "postgres"

        def sealed(given):
            return {"connect": {k: connect_settings.SEALED + encrypt_secret(v) if k in ("password", "api_key") and v else v for k, v in given.items()}}
        login = {"host": "h", "port": 1, "database_name": "d", "username": "u", "password_encrypted": encrypt_secret("x"), "config": sealed(s["settings"])}
        if self.pushed:
            given = s["settings"]
            login = {"host": given["host"], "port": given["port"], "database_name": given["database_name"], "username": given["username"],
                     "password_encrypted": encrypt_secret(given["password"]), "config": {}}
        self.origin.make()
        source = self.w.add(Source(source_name=f"s-{uuid.uuid4().hex[:6]}", connector_definition_id=self.w.kind(s["kind"], "source"), connector_version="1",
                                   bank_id=self.w.bank, **login))
        for store in LIVE["stores"]:
            kind, settings = store["kind"], dict(store["settings"])
            if bool(store.get("look")) != seen:
                continue
            self.stores[kind] = None
            if seen:
                self.stores[kind] = Store(kind, store["look"])
                store_schema(self.stores[kind])
            if kind in VECTORS:
                settings |= {"embed_url": running.embeds, "embed_model": "m", "embed_dimensions": 8, "rights": "everyone", "allow_http": True, "text_columns": "mail"}
            dest = self.w.destination(kind, settings if kind in ("postgres", "iceberg") else sealed(settings))
            conn = self.conns[kind] = self.w.add(Connection(connection_name=f"c-{kind}", source_id=source.source_id, destination_id=dest.destination_id,
                                                            sync_mode="cdc", sync_type="CDC", bank_id=self.w.bank, status="active"))
            stream = self.w.add(Stream(connection_id=conn.connection_id, stream_name="p", source_schema_name=self.origin.schema, source_table_name=self.origin.table,
                                       destination_table_name="people", destination_schema_name=SCHEMA, sync_mode="cdc", is_enabled=True,
                                       primary_keys=[self.origin.name("id")], transform_overrides={"transforms": []}))
            if chosen:
                self.w.add(CaptureColumns(stream_id=stream.stream_id, columns=chosen[0], renames=chosen[1], emptied=[]))
            if self.pushed:
                self.w.add(_schema(self.w, conn))
        running.db.commit()
        if self.pushed:
            self.push(range(1, ROWS + 1))
        for kind in self.stores if seen else ():
            until(lambda: self.count(kind) == ROWS, f"{kind} has the rows; the services say: {running.log()[-3000:]}", 180, 1)

    def push(self, ids, load=True):
        """Stands in for the capture worker of a PostgreSQL source."""
        from app.models.platform import TableSchema
        with self.origin.engine.connect() as c:
            lsn = int(c.exec_driver_sql("SELECT pg_current_wal_insert_lsn() - '0/0'::pg_lsn").scalar())
            rows = [dict(r._mapping) for r in c.exec_driver_sql(
                "SELECT id, mail, amount::text, to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"') AS at, secret "
                f"FROM {self.origin.schema}.{self.origin.table} WHERE id = ANY(ARRAY[{','.join(map(str, ids)) or '0'}]::bigint[])")]
        for kind, conn in self.conns.items():
            lane = {"postgres": "transforms", "iceberg": "sink"}.get(kind, "connect")
            head = {"format": 2, "type": "cdc_transform" if rows else "heartbeat", "connection_id": str(conn.connection_id), "epoch": 1, "safe_pos": [lsn, 0, 0]}
            if rows:
                schema_id = self.r.db.query(TableSchema.schema_id).filter(TableSchema.connection_id == conn.connection_id).scalar()
                head |= {"source_schema": self.origin.schema, "source_table": self.origin.table, "dest_schema": SCHEMA, "dest_table": "people", "primary_keys": ["id"],
                         "schema_id": schema_id, "snapshot": False, "transform_steps": [],
                         "events": [{"op": "UPDATE", "pk": {"id": r["id"]}, "pos": [lsn, 0, 0], "ts": 1, "after": r} for r in rows]}
            self.r.rdb.xadd(f"fusion:{lane}:stream:{conn.connection_id}", {"task": json.dumps(head)})
            self.r.rdb.sadd(f"fusion:{lane}:active_connections", str(conn.connection_id))

    def columns(self):
        return {n: self.origin.name(n) for n in ("id", "mail", "amount", "at", "secret")}

    def count(self, kind):
        try:
            return int(self.sql(kind, "SELECT count(*) FROM {t}").strip() or 0)
        except Exception:  # not there yet
            return 0

    def sql(self, kind, query):
        q = "`" if kind == "clickhouse" else '"'
        names = {n: f"{q}{c}{q}" for n, c in self.columns().items()}
        # In ClickHouse people is a view that shows the newest version of each row.
        t = f"{SCHEMA}.people" + ("__versions" if kind == "clickhouse" and not query.startswith("SELECT") else "")
        return self.stores[kind].ask(query.format(t=t, **names))

    def compare(self, kind, status=None, **more):
        body = {"connection_id": str(self.conns[kind].connection_id), "table_ref": f"{SCHEMA}.people", **more}
        run = self.r.call("POST", "/proofs/runs", body, status)
        return run if status else self.finished(run["proof_run_id"])

    def finished(self, run_id):
        def over():
            if self.pushed:
                self.push([])  # the capture worker tells how far it is
            self.origin.busy()
            run = self.r.call("GET", f"/proofs/runs/{run_id}")
            return run if run["verdict"] else None
        return until(over, f"the comparison is over; the services say: {self.r.log()[-3000:]}", 240, 3)


def _schema(world, conn):
    from app.models.platform import TableSchema
    return TableSchema(connection_id=conn.connection_id, source_schema=LIVE["source"]["schema"], source_table="proof_people", fingerprint=uuid.uuid4().hex,
                       primary_keys=["id"], bank_id=world.bank, columns=[
                           {"name": "id", "type": "long"}, {"name": "mail", "type": "string"}, {"name": "amount", "type": "decimal", "precision": 12, "scale": 2},
                           {"name": "at", "type": "timestamptz"}, {"name": "secret", "type": "string"}])


def store_schema(look):
    look.ask(f"DROP DATABASE IF EXISTS {SCHEMA} SYNC" if look.kind == "clickhouse" else f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE")


VECTORS = ("qdrant", "pgvector", "opensearch")
SPOIL = {"postgres": ("DELETE FROM {t} WHERE {id} IN (7, 8)", "UPDATE {t} SET {amount} = 1 WHERE {id} = 9",
                      "INSERT INTO {t} ({id}, {mail}) VALUES (9001, 'nobody@example.test')"),
         "clickhouse": ("ALTER TABLE {t} DELETE WHERE {id} IN (7, 8) SETTINGS mutations_sync = 2",
                        "ALTER TABLE {t} UPDATE {amount} = 1 WHERE {id} = 9 SETTINGS mutations_sync = 2",
                        "INSERT INTO {t} ({id}, {mail}) VALUES (9001, 'nobody@example.test')")}


def test_a_copy_is_compared_and_repaired(running):
    from app.models.platform import LegalHold, SuppressedPerson
    from app.services.platform import privacy
    p = Path(running)
    for kind in p.stores:
        run = p.compare(kind)
        assert run["verdict"] == "same", (kind, run, running.log()[-3000:])
        assert run["counts"]["source_rows"] == ROWS and len(run["result"]["columns_compared"]) >= 5, run["result"]

        for query in SPOIL[kind]:
            p.sql(kind, query)
        run = p.compare(kind)
        assert run["verdict"] == "differs" and [run["counts"][k] for k in ("missing", "extra", "different")] == [2, 1, 1], (kind, run)
        [alert] = [a for a in alerts(running) if a.connection_id == p.conns[kind].connection_id] or [None]
        assert alert is not None and not alert.resolved

    # Two people leave: one is only in the source, the other also still in the copy.
    running.world.person_key(p.origin.name("mail"), ref=f"{SCHEMA}.people")
    for kind, conn in p.conns.items():
        for person in ("p8@example.test", "P10@example.test"):
            running.world.add(SuppressedPerson(bank_id=running.world.bank, table_ref=f"{SCHEMA}.people", connection_id=conn.connection_id,
                                               person_hash=privacy.person_hash(person)))
    hold = running.world.add(LegalHold(bank_id=running.world.bank, reason="court", table_ref=f"{SCHEMA}.people", requested_by=running.world.user))
    running.db.commit()
    for kind in p.stores:
        before = p.sql(kind, "SELECT max({id}) FROM {t}")
        p.compare(kind, status=409, repair=True)
        assert p.sql(kind, "SELECT max({id}) FROM {t}") == before
    hold.released_at = privacy.now()
    hold.release_requested_by, hold.released_by = running.world.user, running.world.approver
    running.db.commit()

    for kind, conn in p.conns.items():
        lane = f"fusion:{'transforms' if kind == 'postgres' else 'connect'}:stream:{conn.connection_id}"
        with following(running.rdb, lane) as sent:
            run = p.compare(kind, repair=True)
        assert run["verdict"] == "repaired", (kind, run, running.log()[-3000:])
        keys = {str(next(iter(e["pk"].values()))): e["op"] for e in sent}
        assert keys == {"7": "UPDATE", "9": "UPDATE", "10": "DELETE", "9001": "DELETE"}, (kind, keys)  # 8 is erased and gone: nothing to do
        assert p.count(kind) == ROWS - 2
        assert p.compare(kind)["verdict"] == "same"
        assert all(a.resolved for a in alerts(running) if a.connection_id == conn.connection_id)
    assert "example.test" not in running.log()


@contextmanager
def following(rdb, lane):
    """Every event that is sent meanwhile. The writers remove what they are done with."""
    events, over = [], threading.Event()
    last = (rdb.xrevrange(lane, count=1) or [("0", None)])[0][0]

    def read():
        at = last
        while not over.is_set():
            for _, messages in rdb.xread({lane: at}, block=300) or []:
                for at, f in messages:
                    events.extend(json.loads(f["task"]).get("events", []))
    reader = threading.Thread(target=read, daemon=True)
    reader.start()
    try:
        yield events
    finally:
        over.set()
        reader.join(5)


def alerts(running):
    from app.models.system import Alert
    running.db.rollback()
    return running.db.query(Alert).all()


def test_changes_that_were_lost(running):
    """The source changes and nobody tells the copy, so this works for copies that cannot be changed by hand."""
    from app.models.platform import SuppressedPerson
    from app.services.platform import privacy
    if LIVE["source"]["kind"] != "postgres" or all(s.get("look") for s in LIVE["stores"]):
        pytest.skip("needs a source whose changes this file sends, and a store without look")
    global SCHEMA
    before, SCHEMA = SCHEMA, f"live_{uuid.uuid4().hex[:8]}"
    try:
        p = Path(running, seen=False)
        for kind in p.stores:
            run = until(lambda: next((r for r in [p.compare(kind)] if r["verdict"] in ("same", "partly")), None), f"{kind} is right; {running.log()[-3000:]}", 120, 5)
            assert run["counts"]["source_rows"] == run["counts"]["lake_rows"] == ROWS and (run["verdict"] == "same" or kind in VECTORS), run
        p.origin.change("DELETE FROM TABLE WHERE id = 5")
        p.origin.change("UPDATE TABLE SET amount = 7, mail = 'new@example.test' WHERE id = 6")
        p.origin.do(p.origin.insert(400), p.origin.insert(401))
        for kind in p.stores:
            run = p.compare(kind)
            assert run["verdict"] == "differs" and [run["counts"][k] for k in ("missing", "extra", "different")] == [2, 1, 1], (kind, run, running.log()[-3000:])
        for kind, conn in p.conns.items():
            for person in ("p401@example.test", "p20@example.test"):  # 401 is missing in the copy, 20 is still there
                running.world.add(SuppressedPerson(bank_id=running.world.bank, table_ref=f"{SCHEMA}.people", connection_id=conn.connection_id,
                                                   person_hash=privacy.person_hash(person)))
        running.world.person_key("mail", ref=f"{SCHEMA}.people")
        running.db.commit()
        for kind in p.stores:
            if kind in VECTORS:
                p.compare(kind, status=409, repair=True)
                continue
            run = p.compare(kind, repair=True)
            assert run["verdict"] == "repaired" and run["counts"]["extra"] == 2 and run["counts"]["missing"] == 1, (kind, run, running.log()[-3000:])
            run = p.compare(kind)
            assert run["verdict"] == "same" and run["counts"]["lake_rows"] == ROWS - 1, (kind, run)  # 300 - 5 - 20 + 400
    finally:
        SCHEMA = before


def test_recent_rows_by_schedule(running):
    p = Path(running)
    p.origin.do(p.origin.insert(901, days=0), p.origin.insert(902, days=0))
    if p.pushed:
        p.push([901, 902])
    for kind, conn in p.conns.items():
        until(lambda: p.count(kind) == ROWS + 2, f"{kind} has the new rows; {running.log()[-2000:]}", 90, 1)
        p.sql(kind, SPOIL[kind][1])  # an old row: only a comparison of the whole table sees it
        p.sql(kind, SPOIL[kind][1].replace("= 9", "= 902"))
        made = running.call("POST", "/proofs/schedules", {"connection_id": str(conn.connection_id), "table_ref": f"{SCHEMA}.people", "every_hours": 1,
                                                          "recent": {"time_column": p.origin.name("at"), "hours": 24}, "repair": True})
        run = until(lambda: next(iter(running.call("GET", f"/proofs/runs?connection_id={conn.connection_id}")), None), "lakeops starts it", 60, 1)
        run = p.finished(run["proof_run_id"])
        assert run["proof_schedule_id"] == made["proof_schedule_id"]
        assert run["verdict"] == "repaired" and run["counts"]["different"] == 1 and run["counts"]["source_rows"] == 2, (kind, run, running.log()[-2000:])
        assert running.call("GET", "/proofs/schedules")[0]["last"]["verdict"] == "repaired"
        assert p.compare(kind)["counts"]["different"] == 1


def test_chosen_columns(running):
    if LIVE["source"]["kind"] == "postgres":
        pytest.skip("the rows are sent by this file, which does not leave columns out")
    name = Origin().name
    p = Path(running, ([name("id"), name("amount"), name("at"), name("mail")], {name("mail"): "contact"}))
    for kind in p.stores:
        assert (run := p.compare(kind))["verdict"] == "same", (kind, run)
        p.sql(kind, SPOIL[kind][0])
        assert (run := p.compare(kind, repair=True))["verdict"] == "repaired", (kind, run, running.log()[-2000:])
        assert "secret" not in p.stores[kind].everything()


def test_beside_another_tool(running):
    """A table as Debezium's JDBC sink makes one, and one as Airbyte does: other names, columns of their own, mistakes."""
    p = Path(running)
    kind = next(iter(p.stores))
    p.sql(kind, SPOIL[kind][1])  # ours has one wrong row
    names = p.columns()
    if kind != "postgres":
        pytest.skip("written for PostgreSQL")
    q = {n: f'"{c}"' for n, c in names.items()}
    look = p.stores[kind]
    look.ask(f"""CREATE TABLE {SCHEMA}.debezium_people AS SELECT {q['id']} AS id, {q['mail']} AS mail, {q['amount']}::float8 AS amount, {q['at']}::text AS at,
                 {q['secret']} AS secret, 'false'::text AS __deleted, 'r'::text AS __op FROM {SCHEMA}.people""")
    look.ask(f"UPDATE {SCHEMA}.debezium_people SET amount = 9.25 WHERE id = 9")
    look.ask(f"UPDATE {SCHEMA}.debezium_people SET __deleted = 'true' WHERE id = 20")  # there in the source: missing
    look.ask(f"UPDATE {SCHEMA}.debezium_people SET mail = upper(mail) WHERE id IN (30, 31)")
    look.ask(f"INSERT INTO {SCHEMA}.debezium_people (id, __deleted) VALUES (5000, 'false'), (5001, 'true')")
    look.ask(f"""CREATE TABLE {SCHEMA}.airbyte_people AS SELECT gen_random_uuid()::text AS _airbyte_raw_id, now() AS _airbyte_extracted_at, {q['id']} AS id, {q['mail']} AS mail,
                 {q['amount']} AS amount, {q['at']} AS at FROM {SCHEMA}.people""")  # without the column secret
    look.ask(f"UPDATE {SCHEMA}.airbyte_people SET amount = 9.25 WHERE id = 9")
    dest = str(p.conns[kind].destination_id)
    run = p.compare(kind, other={"destination_id": dest, "schema": SCHEMA, "table": "debezium_people", "name": "Debezium", "deleted_column": "__deleted"})
    beside = run["result"]["beside"]
    assert run["counts"]["different"] == 1 and beside["other"], beside
    assert [beside["other"][k] for k in ("missing", "extra", "different")] == [1, 1, 2], beside
    assert (beside["both_right"], beside["only_ours_wrong"], beside["only_theirs_wrong"], beside["both_wrong"]) == (ROWS - 4, 1, 4, 0)
    assert beside["verdict"]["verdict"] == "differs"
    print(json.dumps(beside["columns"], indent=1))
    run = p.compare(kind, other={"destination_id": dest, "schema": SCHEMA, "table": "airbyte_people", "name": "Airbyte"})
    beside = run["result"]["beside"]
    assert [beside["other"][k] for k in ("missing", "extra", "different")] == [0, 0, 0] and beside["verdict"]["verdict"] == "partly", beside
    assert "secret" in beside["verdict"]["reason"].lower()
    run = p.compare(kind, other={"destination_id": dest, "schema": SCHEMA, "table": "not_there", "name": "Airbyte"})
    assert run["result"]["beside"]["other"] is None and "not_there" in run["result"]["beside"]["reason"]
