"""Reloads of PostgreSQL destinations. Needs a database and a Redis that may be emptied:
POSTGRES_TEST='{"host":"127.0.0.1","port":15432,"username":"postgres","password":"...","database":"postgres"}'
POSTGRES_TEST_REDIS=redis://127.0.0.1:6379/8
"""
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
psycopg2 = pytest.importorskip("psycopg2")
redis = pytest.importorskip("redis")
pytest.importorskip("httpx")

import postgres_events as events  # noqa: E402
from postgres_reload import side_table  # noqa: E402

PG, REDIS = os.getenv("POSTGRES_TEST"), os.getenv("POSTGRES_TEST_REDIS")
real = pytest.mark.skipif(not (PG and REDIS), reason="POSTGRES_TEST and POSTGRES_TEST_REDIS are not set")
COLUMNS = [{"name": "id", "type": "long"}, {"name": "Part", "type": "string"}, {"name": "v", "type": "string"}, {"name": "n", "type": "int"}]


class Killed(BaseException):
    pass


class Plan:
    """Kills the worker at the n-th call that has an effect outside, before or after the effect."""

    def __init__(self, at=0, after=False):
        self.at, self.after, self.calls = at, after, 0

    def __call__(self, do):
        self.calls += 1
        if self.calls == self.at and not self.after:
            raise Killed
        out = do()
        if self.calls == self.at:
            raise Killed
        return out


class Watched:
    def __init__(self, inner, plan):
        self._inner, self._plan = inner, plan

    def __getattr__(self, name):
        found = getattr(self._inner, name)
        if not callable(found) or name not in ("xack", "delete", "hset", "set", "sadd", "xreadgroup", "lpush", "execute", "pipeline"):
            return found
        if name == "pipeline":
            return lambda **kw: Pipe(found(**kw), self._plan)
        return lambda *a, **kw: self._plan(lambda: found(*a, **kw))


class Pipe(Watched):
    def __getattr__(self, name):
        return getattr(self._inner, name)

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self._inner.reset()

    def execute(self):
        return self._plan(self._inner.execute)


class Plane:
    def __init__(self):
        self.tables = [{"source_schema": "s", "source_table": t, "dest_schema": "re load", "dest_table": t, "enabled": True, "shared": False} for t in ("t", "u")]
        self.reports, self.alerts, self.fail = [], [], None
        self.contracts, self.contract_reports = {}, []

    def get(self, path):
        if self.fail and self.fail in path:
            raise RuntimeError("the control plane is away")
        if path.endswith("/destination-settings"):
            return {"destination": {"connector_type": "postgres", "connection_config": json.loads(PG)}}
        if path.startswith("/table-schemas/"):
            return {"columns": COLUMNS}
        if path.startswith("/privacy/suppressed"):
            return {"tables": {}, "valid_for_seconds": 150}
        if path == "/contracts/c":
            return {"digest": "x", "tables": self.contracts}
        assert path == "/connect/connections/c/tables"
        return {"tables": self.tables}

    def post(self, path, body):
        if self.fail and self.fail in path:
            raise RuntimeError("the control plane is away")
        if path.endswith("/reloaded"):
            self.reports.append(body["tables"])
        elif path == "/contracts/c/report":
            self.contract_reports.append(body)
        else:
            self.alerts.append(body["alert_type"])


class Bench:
    def __init__(self):
        self.r, self.cp = redis.Redis.from_url(REDIS, decode_responses=True), Plane()
        self.pg = psycopg2.connect(**events.connect_args(json.loads(PG)))
        self.pg.autocommit = True
        self.empty()

    def empty(self):
        self.r.flushdb()
        self.cp.reports.clear()
        self.sql('DROP SCHEMA IF EXISTS "re load" CASCADE')

    def sql(self, text):
        with self.pg.cursor() as cur:
            cur.execute(text)
            return cur.fetchall() if cur.description else []

    def send(self, *list_):
        """"begin t 1", "again t 2" (a reload), "load t 2 1 3", "live t 2 -3 4", "empty t 2 40", "complete 2". 5@30 is the row 5 at the place 30 of the log."""
        for text in list_:
            what, *w = text.split()
            if what in ("replay", "force"):
                self.r.xadd(events.STREAM_KEY_PREFIX + "c", {"task": json.dumps({"format": 2, "type": "replay", "letter": w[0], "force": what == "force"})})
                continue
            table = "" if what == "complete" else w.pop(0)
            m = {"format": 2, "type": {"begin": "snapshot_begin", "again": "snapshot_begin", "complete": "snapshot_complete", "empty": "truncate"}.get(what, "cdc_transform"),
                 "connection_id": "c", "epoch": int(w[0]), "ts": 5, "source_schema": "s", "source_table": table, "dest_schema": "re load", "dest_table": table,
                 "schema_id": 7, "primary_keys": ["id", "Part"], "transform_steps": [], "snapshot": what == "load", "reload": what == "again", "events": []}
            if what == "empty":
                m["safe_pos"] = [int(w.pop()), 0, 0]
            for k in w[1:]:
                k, _, at = k.partition("@")
                pk = {"id": abs(int(k)), "Part": "x"}
                m["events"].append({"pos": [int(at or 0), 0, 0], "pk": pk, **({"op": "DELETE", "after": None} if k[0] == "-" else {"op": "INSERT", "after": {**pk, "v": text, "n": 1}})})
            self.last = self.r.xadd(events.STREAM_KEY_PREFIX + "c", {"task": json.dumps(m)})

    def delivery(self, plan=None):
        return events.Delivery("c", Watched(self.r, plan or Plan()), self.cp, None, None)

    def work(self, plan=None):
        d = self.delivery(plan)
        if plan:
            class Conn(psycopg2.extensions.connection):
                def commit(self):
                    plan(super().commit)
            d._connect()
            d.pg.close()
            d.pg = psycopg2.connect(connection_factory=Conn, **events.connect_args(json.loads(PG)))
        try:
            while d._has_work():
                d._next()
        finally:
            d.close()

    def rows(self):
        out = []
        for t in ("t", "u"):
            if self.sql(f"""SELECT to_regclass('"re load".{t}')""")[0][0]:
                out += [f"{t}/{i}" for (i,) in self.sql(f'SELECT id FROM "re load".{t} ORDER BY id')]
        return " ".join(out)

    def clean(self):
        assert self.sql("SELECT relname FROM pg_class WHERE relname LIKE '\\_cdc\\_reload%'") == []
        assert self.r.keys("fusion:transforms:guard:*") == []


@pytest.fixture
def b():
    bench = Bench()
    yield bench
    bench.empty()
    bench.pg.close()


@real
def test_rows_deleted_during_a_pause(b):
    b.send("begin t 1", "begin u 1", "load t 1 1 2 3", "load u 1 1 2", "complete 1", "live t 1 4")
    b.work()
    assert b.rows() == "t/1 t/2 t/3 t/4 u/1 u/2" and b.cp.reports == []
    b.clean()
    b.send("again t 2", "again u 2", "load t 2 1 3 5", "live t 2 6 -5", "load u 2 1")
    b.work()
    assert b.rows() == "t/1 t/2 t/3 t/4 t/6 u/1 u/2"
    b.send("complete 2", "live t 2 7")
    b.work()
    assert b.rows() == "t/1 t/3 t/6 t/7 u/1"
    assert b.cp.reports == [[{"table_ref": "re load.t", "removed": 2, "kept_because": ""}, {"table_ref": "re load.u", "removed": 1, "kept_because": ""}]]
    b.clean()
    b.send("again t 3", "complete 3")
    b.work()
    assert b.rows() == "u/1"
    b.clean()


@real
def test_a_begin_of_another_table_does_not_forget_changed_keys(b):
    b.send("begin t 1", "live t 1 -3", "begin u 2", "load t 1 3 4", "load u 2 1", "complete 2")
    b.work()
    assert b.rows() == "t/4 u/1"


EMPTIED = ["begin t 1", "load t 1 1@10 2@10", "live t 1 4@20", "empty t 1 30", "load t 1 3@10 5@40", "live t 1 6@50", "empty t 1 30", "complete 1", "live t 1 7@60"]


@real
@pytest.mark.parametrize("after", [False, True])
def test_emptied_while_it_loads(b, after):
    """Rows that were read before the source emptied the table arrive after that."""
    at, killed = 0, True
    while killed:
        at += 1
        b.empty()
        b.send(*EMPTIED)
        killed = False
        try:
            b.work(Plan(at, after))
        except Killed:
            killed = True
            b.work()
        assert b.rows() == "t/5 t/6 t/7", f"killed at {at}"
    assert at > 20


@real
def test_a_shared_table_is_not_emptied(b):
    b.cp.tables[0]["shared"] = True
    b.send("live t 1 1", "live u 1 1", "empty t 1 30", "empty u 1 30")
    b.work()
    assert b.rows() == "t/1" and b.cp.alerts == ["connect_not_emptied"]


SCRIPT = ["begin t 1", "load t 1 1 2 3", "complete 1", "live t 1 4", "again t 2", "again u 2", "load t 2 1 3", "live t 2 6 -3", "load u 2 1", "complete 2",
          "live t 2 7", "again t 3", "load t 3 1", "again t 3", "load t 3 1 7", "again t 4", "load t 4 1 7", "live t 4 8", "complete 4", "live u 4 9"]


@real
@pytest.mark.parametrize("after", [False, True])
def test_killed_anywhere(b, after):
    at = 0
    while True:
        at += 1
        b.empty()
        b.send(*SCRIPT)
        plan = Plan(at, after)
        try:
            b.work(plan)
        except Killed:
            b.work()
            assert b.rows() == "t/1 t/7 t/8 u/1 u/9", f"killed at {at}"
            assert [[(x["table_ref"], x["removed"]) for x in r] for r in unrepeated(b.cp.reports)] == \
                [[("re load.t", 2), ("re load.u", 0)], [("re load.t", 1)]], f"killed at {at}"
            continue
        assert at > 60 and b.rows() == "t/1 t/7 t/8 u/1 u/9"
        return


def unrepeated(reports):
    return [r for i, r in enumerate(reports) if i == 0 or r != reports[i - 1]]


@real
@pytest.mark.parametrize("why", ["switched off", "something else", "set aside", "lost", "cannot be made"])
def test_rows_that_must_stay(b, why):
    b.send("begin t 1", "begin u 1", "load t 1 1 2", "load u 1 1 2", "complete 1")
    b.work()
    if why == "cannot be made":
        b.sql(f'CREATE VIEW "re load".{side_table("t")} AS SELECT 1')  # DROP TABLE refuses it
    b.send("again t 2", "again u 2")
    b.work()
    if why == "switched off":
        b.cp.tables[0]["enabled"] = False
    elif why == "something else":
        b.cp.tables[0]["shared"] = True
    elif why == "set aside":
        b.sql('ALTER TABLE "re load".t ADD CONSTRAINT no3 CHECK (id <> 3)')
    elif why == "lost":
        b.send("load t 2 9")
        b.r.xreadgroup(events.CONSUMER_GROUP, events.CONSUMER, {events.STREAM_KEY_PREFIX + "c": ">"})
        b.r.xdel(events.STREAM_KEY_PREFIX + "c", b.last)
    b.send("load t 2 3", "load u 2 1", "complete 2")
    b.work()
    want = {"set aside": "t/1 t/2 u/1", "lost": "t/1 t/2 t/3 u/1 u/2"}.get(why, "t/1 t/2 t/3 u/1")
    assert b.rows() == want
    first = b.cp.reports[0][0]
    assert first["removed"] == 0 and why in first["kept_because"], first
    assert b.cp.alerts == {"lost": ["connect_entries_lost"], "set aside": ["sink_dead_letter"]}.get(why, [])


@real
def test_no_answer_no_removal(b):
    b.send("begin t 1", "load t 1 1 2", "complete 1")
    b.work()
    b.send("again t 2", "load t 2 1", "complete 2")
    b.cp.fail = "/tables"
    with pytest.raises(RuntimeError):
        b.work()
    assert b.rows() == "t/1 t/2"
    b.cp.fail = "/reloaded"
    with pytest.raises(RuntimeError):
        b.work()
    b.cp.fail = None
    b.work()
    assert b.rows() == "t/1" and b.cp.reports[0][0]["removed"] == 1  # the number is not lost
    b.clean()


def test_name_of_the_key_table():
    names = {side_table("ü" * n) for n in range(1, 60)} | {side_table("x" * 80), side_table("x" * 81)}
    assert len(names) == 61 and all(len(n.encode()) <= 63 for n in names)


@real
def test_an_idle_connection_asks_who_is_erased(b):
    asked, get = [], b.cp.get
    b.cp.get = lambda path: (asked.append(path), get(path))[1]
    d = b.delivery()
    d.run(lambda: False)
    d.run(lambda: False)
    assert d.failures == 0 and len([p for p in asked if p.startswith("/privacy/suppressed")]) == 1
    d.close()
    other = b.delivery()
    other.other_type = "iceberg"  # written by older code, which keeps nobody out: it must not say that it has the list
    asked.clear()
    other.run(lambda: False)
    assert asked == []


@real
def test_a_schema_that_another_connection_makes_meanwhile():
    """Both find no schema. The second one waits for the first, and its transaction goes on."""
    import threading

    from postgres_table import Table
    first, second, clean = (psycopg2.connect(**events.connect_args(json.loads(PG))) for _ in range(3))
    clean.autocommit = True
    clean.cursor().execute("DROP SCHEMA IF EXISTS cdc_meanwhile CASCADE")
    failed = []

    def make():
        try:
            with second, second.cursor() as cur:
                cur.execute("CREATE TEMP TABLE before_it (a int)")
                Table(cur, "cdc_meanwhile", "t", ["id"], {"id": "BIGINT"})
                cur.execute("SELECT count(*) FROM before_it")
        except Exception as exc:
            failed.append(exc)

    try:
        first.cursor().execute("CREATE SCHEMA cdc_meanwhile")
        thread = threading.Thread(target=make)
        thread.start()
        thread.join(1)
        assert thread.is_alive(), "it did not wait for the other one"
        first.commit()
        thread.join(10)
        assert not thread.is_alive() and not failed, failed
    finally:
        first.close()
        clean.cursor().execute("DROP SCHEMA IF EXISTS cdc_meanwhile CASCADE")
        second.close()
        clean.close()
