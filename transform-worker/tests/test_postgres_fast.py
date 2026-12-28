"""The fast lane writes what the slower way writes. Needs what test_postgres_reload.py needs."""
import json
import os
import random
import sys

import pytest

sys.path.insert(0, os.path.dirname(__file__))
pytest.importorskip("duckdb")
pytest.importorskip("psycopg2")

import postgres_events as events  # noqa: E402
import postgres_fast  # noqa: E402
import postgres_prepare  # noqa: E402
from postgres_table import Table  # noqa: E402
from test_postgres_reload import b, real  # noqa: E402,F401

TYPES = [("id", "long"), ("Part", "string"), ("v", "string"), ("n", "int"), ("d", "decimal"), ("ok", "boolean"), ("doc", "struct"), ("day", "date"),
         ("at", "timestamptz"), ("raw", "binary"), ("f", "double")]
SCHEMA = [{"name": n, "type": t, **({"precision": 12, "scale": 2} if t == "decimal" else {})} for n, t in TYPES]
TEXTS = ["plain", "", "tab\there", "line\nbreak\r", "back\\slash \\N", "\\.", "ünï 漢字 🙂", "a,b;\"c\"'d'", None]


@pytest.fixture
def lane(b, monkeypatch):  # noqa: F811
    """How often rows went each way."""
    seen = {"copy": 0, "replace": 0, "slow": 0}
    monkeypatch.setattr(postgres_fast, "FROM_BYTES", 0)
    for name, method in (("copy", "copy_new"), ("replace", "replace"), ("slow", "upsert")):
        def counted(self, cur, *a, _name=name, _was=getattr(Table, method)):
            seen[_name] += 1
            return _was(self, cur, *a)
        monkeypatch.setattr(Table, method, counted)
    get = b.cp.get
    monkeypatch.setattr(b.cp, "get", lambda path: {"columns": SCHEMA} if path == "/table-schemas/8" else get(path))
    return seen


def message(rows, table="t", schema=8, **more):
    return {"format": 2, "type": "cdc_transform", "connection_id": "c", "epoch": 1, "ts": 5, "source_schema": "s", "source_table": table, "dest_schema": "re load",
            "dest_table": table, "schema_id": schema, "primary_keys": ["id", "Part"], "transform_steps": [], "snapshot": False,
            "events": [{"op": op, "pos": [i, 0, 0], "pk": {"id": key, "Part": "x"}, "after": None if op == "DELETE" else {"id": key, "Part": "x", **row}}
                       for i, (op, key, row) in enumerate(rows)], **more}


def put(b, *messages):  # noqa: F811
    for m in messages:
        b.r.xadd(events.STREAM_KEY_PREFIX + "c", {"task": json.dumps(m)})


def random_row(rnd):
    return {"v": rnd.choice(TEXTS), "n": rnd.choice([0, -5, 2**31 - 1, None]), "d": rnd.choice(["1.25", 7, 0.5, None]), "ok": rnd.choice([True, False, None]),
            "doc": rnd.choice([{"a": ["ü\n", None, 1.5]}, [1, 2], '{"b": "x\\ty"}', None]), "day": rnd.choice(["2026-02-28", None]),
            "at": rnd.choice(["2026-02-28T10:11:12.123456Z", None]), "raw": rnd.choice(["AAH/", "", None]), "f": rnd.choice([1e300, -0.1, 3, None])}


def content(b, table="t"):  # noqa: F811
    return b.sql(f'SELECT id, "Part", v, n, d, ok, doc::text, day, at, raw::text, f FROM "re load".{table} ORDER BY id')


@real
@pytest.mark.parametrize("seed", range(6))
def test_both_ways_write_the_same(b, lane, monkeypatch, seed):  # noqa: F811
    rnd = random.Random(seed)
    stream = []
    for n in range(60):
        rows = [(rnd.choice(["INSERT", "UPDATE", "UPDATE", "DELETE"]) if seed % 2 else "INSERT", rnd.randrange(400) if seed % 3 else n * 30 + i, random_row(rnd)) for i in range(25)]
        stream.append(message(rows, rnd.choice("tu") if seed > 2 else "t"))
    put(b, *stream)
    b.work()
    fast = [content(b, t) for t in ("tu" if seed > 2 else "t")]
    assert lane["copy"] + lane["replace"] > 0 and lane["slow"] == 0
    b.empty()
    monkeypatch.setattr(postgres_fast.Fast, "run", lambda *a: False)
    put(b, *stream)
    b.work()
    assert lane["slow"] > 0 and fast == [content(b, t) for t in ("tu" if seed > 2 else "t")] and fast[0]


@real
def test_new_rows_are_copied_and_known_ones_replaced(b, lane):  # noqa: F811
    rows = [("INSERT", i, {"v": "a"}) for i in range(100)]
    put(b, message(rows))
    b.work()
    assert (lane["copy"], lane["replace"], lane["slow"]) == (1, 0, 0)
    put(b, message([("INSERT", i, {"v": "b"}) for i in range(50, 150)]))  # some of them again
    b.work()
    assert (lane["copy"], lane["replace"], lane["slow"]) == (2, 1, 0)
    assert b.sql('SELECT v, count(*) FROM "re load".t GROUP BY v ORDER BY v') == [("a", 50), ("b", 100)]


@real
def test_a_value_that_does_not_fit_goes_the_slower_way(b, lane):  # noqa: F811
    put(b, message([("INSERT", 1, {"n": 1}), ("INSERT", 2, {"n": "private"}), ("INSERT", 3, {"v": "zero\x00byte"})]), message([("UPDATE", 1, {"n": 4})]))
    b.work()
    assert lane["slow"] > 0 and b.sql('SELECT id, n FROM "re load".t ORDER BY id') == [(1, 4), (2, None), (3, None)]
    letters = [fields["reason"] for _, fields in b.r.xrange("fusion:connect:dead:c")]
    assert len(letters) == 2 and not any("private" in x for x in letters)


@real
def test_older_loaded_rows_do_not_replace_newer_changes(b, lane):  # noqa: F811
    b.send("begin t 1")
    put(b, message([("UPDATE", 1, {"v": "new"}), ("DELETE", 2, None)]), message([("INSERT", i, {"v": "old"}) for i in (1, 2, 3)], snapshot=True), message([("UPDATE", 3, {"v": "new"})]))
    b.work()
    assert lane["slow"] == 0 and b.sql('SELECT id, v FROM "re load".t ORDER BY id') == [(1, "new"), (3, "new")]
    b.send("complete 1")
    b.work()
    b.clean()


@real
def test_new_columns_and_other_tables_in_one_stream(b, lane):  # noqa: F811
    put(b, *[message([("INSERT", i, {})], schema=7) for i in range(5)], *[message([("INSERT", i, {"d": "2"})], table) for i in range(5, 10) for table in "tu"])
    b.work()
    assert b.sql('SELECT count(*), count(d) FROM "re load".t') == [(10, 5)] and b.sql('SELECT count(*) FROM "re load".u') == [(5,)]


@real
def test_erased_people_contracts_and_letters_are_left_to_the_slower_way(b, lane, monkeypatch):  # noqa: F811
    monkeypatch.setenv("PERSON_HASH_KEY", "k" * 32)
    get = b.cp.get
    gone = {"tables": {"re load.t": {"person_field": "v", "people": ["0" * 64]}}, "valid_for_seconds": 150}
    monkeypatch.setattr(b.cp, "get", lambda path: gone if path.startswith("/privacy/") else get(path))
    put(b, message([("INSERT", 1, {"v": "a"})]))
    b.work()
    assert lane == {"copy": 0, "replace": 0, "slow": 1}
    monkeypatch.setattr(b.cp, "get", get)
    b.r.xadd("fusion:connect:dead:c", {"task": "{}"})
    put(b, message([("INSERT", 2, {"v": "a"})]))
    b.work()
    assert lane == {"copy": 0, "replace": 0, "slow": 2}


def test_a_helper_refuses_what_it_does_not_know():
    shape = {("re load", "t", 8, ("id", "Part")): ([n for n, _ in TYPES], ["bigint"] + ["text"] * 10)}
    ask = lambda m: postgres_prepare.prepare([json.dumps(m)], shape, True)  # noqa: E731
    good = ask(message([("INSERT", 1, {"v": "a"}), ("DELETE", 2, None), ("INSERT", 1, {"v": "b"})]))
    assert good.changes == 3 and len(good.parts[0].lines) == len(good.parts[0].gone) == 1 and len(good.parts[0].hashes) == 2 and b"\tb\t" in good.parts[0].lines[0]
    assert ask(message([("INSERT", 1, {})], schema=9)).unknown["schema_id"] == 9
    other_key = message([("INSERT", 1, {})])
    other_key["events"][0]["after"]["id"] = 2
    for wrong in (other_key, message([("INSERT", 1, {"strange": 1})]), message([("INSERT", 1, {"v": "\x00"})]), message([], transform_steps=[{"type": "mask"}]), message([], format=1), message([], type="truncate")):
        with pytest.raises(postgres_prepare.Slower):
            ask(wrong)


def test_a_helper_that_dies_is_replaced_and_knows_no_secret(monkeypatch):
    monkeypatch.setenv("WORKER_TOKEN", "hidden")
    helpers = postgres_prepare.Helpers(1)
    assert helpers.submit([], {}, False).result(20).parts == []
    process = helpers._pool.submit(lambda: helpers._mine.process).result()
    if os.path.exists(f"/proc/{process.pid}/environ"):
        with open(f"/proc/{process.pid}/environ", "rb") as f:
            assert b"hidden" not in f.read()
    process.kill()
    process.wait()
    assert helpers.submit([], {}, False).result(20).parts == []


@real
def test_an_old_batch_is_not_written_over_a_newer_one(b, lane, monkeypatch):  # noqa: F811
    """Two workers have read the same batch. The slower one comes after the other has written it, and a newer one."""
    put(b, message([("INSERT", i, {"v": "old"}) for i in range(10)]))
    slow, quick = b.delivery(), b.delivery()
    write, late = postgres_fast.Fast._write, []

    def first_the_other(self, batch):
        if self.d is slow and not late:
            late.append(len(batch.ids))
            slow.turn.over()  # as when its time has run out
            quick.run(lambda: False)
            put(b, message([("UPDATE", i, {"v": "new"}) for i in range(10)]))
            quick.run(lambda: False)
        return write(self, batch)

    monkeypatch.setattr(postgres_fast.Fast, "_write", first_the_other)
    slow.run(lambda: False)
    assert late == [1] and slow.failures == quick.failures == 0
    assert b.sql('SELECT v, count(*) FROM "re load".t GROUP BY v') == [("new", 10)]


@real
def test_one_worker_at_a_time_and_the_next_when_it_is_gone(b, lane):  # noqa: F811
    one, two = b.delivery(), b.delivery()
    put(b, message([("INSERT", 1, {"v": "a"})]))
    assert one.turn.mine() and one.turn.mine() and not two.turn.mine()
    two.run(lambda: False)
    assert two.not_before > 0 and lane == {"copy": 0, "replace": 0, "slow": 0}
    one.turn.over()
    two.turn.over()
    two.run(lambda: False)
    assert lane["copy"] == 1 and b.r.get(two.turn.key) is None
