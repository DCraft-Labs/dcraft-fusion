"""Data contracts in the PostgreSQL writer."""
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(__file__))

from test_postgres_reload import Bench, b, real  # noqa: F401

import postgres_contracts as contracts  # noqa: E402
import postgres_events as events  # noqa: E402

with open(os.path.join(os.path.dirname(__file__), "contract_cases.json"), encoding="utf-8") as f:
    SHARED = json.load(f)


@pytest.mark.parametrize("case", SHARED["cases"], ids=lambda c: c["row"][:40])
def test_shared_cases(case):
    rules = contracts.Rules(SHARED["rules"])
    assert sorted(rules.specs[i]["id"] for i in rules.broken(json.loads(case["row"]))) == case["broken"]


class Plane:
    def __init__(self, tables):
        self.tables, self.reports, self.away = tables, [], False

    def get(self, path):
        assert path == "/contracts/c"
        if self.away:
            raise OSError("away")
        return {"digest": "x", "tables": json.loads(json.dumps(self.tables))}

    def post(self, path, body):
        if self.away:
            raise OSError("away")
        self.reports.append(body)


def table(action, **more):
    return {"re load.t": {"contract_id": "k", "number": 3, "rules": [
        {"id": "allowed:v", "column": "v", "check": "allowed", "action": action, "values": ["new"], "number": False}], **more}}


def message(*values, schema=7):
    return {"type": "cdc_transform", "dest_schema": "Re load", "dest_table": "t", "schema_id": schema, "events": [{"op": "INSERT", "after": {"v": v}} for v in values]}, "1-0"


def test_no_list_no_writing_and_counts_are_kept():
    plane = Plane(table("warn"))
    c = contracts.Contracts(plane, "c")
    plane.away = True
    with pytest.raises(RuntimeError, match="cannot be loaded"):
        c.look()
    plane.away = False
    c.look()
    assert c.check([message("new", "bad", None)]) == {}
    c.written()
    c._looked = float("-inf")
    plane.away = True
    c.look()  # the last list stays
    plane.away, c._looked = False, float("-inf")
    c.look()
    assert plane.reports == [{"digest": "x", "checked": [{"contract_id": "k", "number": 3, "rows": 3, "broken": {"allowed:v": 1}}], "waiting": []}]


def test_columns_that_are_not_agreed():
    plane = Plane(table("warn", schemas={"7": True}))
    c = contracts.Contracts(plane, "c")
    c.look()
    assert c.check([message("new")]) == {}
    with pytest.raises(RuntimeError, match="does not know the columns 8"):
        c.check([message("new", schema=8)])
    plane.tables = table("warn", schemas={"7": True, "8": False})
    with pytest.raises(contracts.Held):
        c.check([message("new", "new", schema=8)])
    assert plane.reports[-1]["waiting"] == [{"contract_id": "k", "rule_id": "schema", "rows": 2}]


def send(b, *rows):  # noqa: F811
    """"5 new" is a row, "5 -" its deletion."""
    changes = []
    for row in rows:
        key, v = row.split()
        pk = {"id": int(key), "Part": "x"}
        changes.append({"pos": [1, 0, 0], "pk": pk, "op": "DELETE" if v == "-" else "UPDATE", "after": None if v == "-" else {**pk, "v": v, "n": 1}})
    b.r.xadd(events.STREAM_KEY_PREFIX + "c", {"task": json.dumps({
        "format": 2, "type": "cdc_transform", "connection_id": "c", "epoch": 1, "ts": 5, "source_schema": "s", "source_table": "t", "dest_schema": "re load",
        "dest_table": "t", "schema_id": 7, "primary_keys": ["id", "Part"], "transform_steps": [], "snapshot": False, "reload": False, "events": changes})})


def stored(b):  # noqa: F811
    return " ".join(f"{i}{v}" for i, v in b.sql('SELECT id, v FROM "re load".t ORDER BY id'))


@real
def test_rows_are_set_aside_and_sent_again(b):  # noqa: F811
    b.cp.contracts = table("aside")
    send(b, "1 new", "2 new", "3 bad", "4 bad", "5 new", "6 new", "6 bad")
    send(b, "1 bad", "3 new", "5 -", "7 bad")
    b.work()
    assert stored(b) == "1new 2new 3new 6new"
    letters = b.r.xrange("fusion:connect:dead:c")
    waits = {json.loads(f["task"])["events"][0]["pk"]["id"]: i for i, f in letters}
    assert sorted(waits) == [1, 4, 6, 7] and "status" not in letters[0][1]["reason"] and "v has a value that is not allowed" in letters[0][1]["reason"]
    send(b, "7 new")
    b.send(*[f"replay {i}" for i in waits.values()])
    b.work()
    assert stored(b) == "1bad 2new 3new 4bad 6bad 7new" and b.r.xlen("fusion:connect:dead:c") == 0


@real
@pytest.mark.parametrize("decision, want", [("warn", "1new 2bad"), ("aside", "1new")])
def test_held_until_somebody_decides(b, decision, want):  # noqa: F811
    b.cp.contracts = table("hold")
    send(b, "1 new", "2 bad")
    d = b.delivery()
    d.run(lambda: False)
    assert d.failures == 0 and b.cp.contract_reports[-1]["waiting"] == [{"contract_id": "k", "rule_id": "allowed:v", "rows": 1}]
    assert b.sql("SELECT to_regclass('\"re load\".t')") == [(None,)] and b.cp.alerts == []
    b.cp.contracts, d.contracts._looked = table(decision), float("-inf")
    d.run(lambda: False)
    d.close()
    assert stored(b) == want and b.cp.contract_reports[-1]["waiting"] == []
