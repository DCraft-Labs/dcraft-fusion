"""A destination that ``cdc_consumer.py`` filled before 2.0 is moved to this writer: its first load removes what is gone."""
import importlib.util
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(__file__))

import postgres_events as events
from test_postgres_reload import PG, Killed, Plan, b, psycopg2, real  # noqa: F401
import json


@pytest.fixture(scope="module")
def older():
    path = os.path.join(os.path.dirname(__file__), "..", "..", "cdc-workers", "cdc_consumer.py")
    spec = importlib.util.spec_from_file_location("cdc_consumer", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def fill(b, older, typed):  # noqa: F811
    """Tables and rows as the older writer leaves them: all text, or with types."""
    types = {"id": "BIGINT", "Part": "TEXT", "v": "TEXT", "n": "INTEGER"} if typed else None
    pg = psycopg2.connect(**events.connect_args(json.loads(PG)))
    for table in ("t", "u"):
        older._ensure_dest_table(pg, "re load", table, ["id", "Part", "v", "n"], ["id", "Part"], types)
        for i in (1, 2, 3):
            older._apply_row(pg, "re load", table, "c", {"id": i, "Part": "x", "v": "old", "n": 0}, ["id", "Part"], 1)
    pg.close()
    b.cp.tables[0]["clear"] = b.cp.tables[1]["clear"] = True


def ids(b, table):  # noqa: F811
    return [(int(i), v) for i, v in b.sql(f'SELECT id, v FROM "re load".{table} ORDER BY id::int')]


@real
@pytest.mark.parametrize("typed", [False, True])
def test_the_first_load_clears_what_is_gone(b, older, typed):  # noqa: F811
    fill(b, older, typed)
    b.send("begin t 1", "begin u 1", "load t 1 1 5", "live t 1 -2 6", "load u 1 3", "complete 1")
    b.work()
    assert [i for i, _ in ids(b, "t")] == [1, 5, 6] and [i for i, _ in ids(b, "u")] == [3]
    assert all(v != "old" for t in ("t", "u") for _, v in ids(b, t))
    assert [(r["table_ref"], r["removed"], r["kept_because"]) for r in b.cp.reports[0]] == [("re load.t", 1, ""), ("re load.u", 2, "")]
    b.clean()
    # Reported, so the control plane does not say "clear" any more. A later load that is no reload removes nothing.
    b.cp.tables[0]["clear"] = b.cp.tables[1]["clear"] = False
    b.send("begin t 2", "load t 2 1", "complete 2")
    b.work()
    assert [i for i, _ in ids(b, "t")] == [1, 5, 6]


@real
def test_killed_anywhere_while_it_is_moved(b, older):  # noqa: F811
    killed, at = True, 0
    while killed:
        at, killed = at + 1, False
        b.empty()
        fill(b, older, True)
        b.send("begin t 1", "load t 1 1 5", "live t 1 6", "complete 1")
        try:
            b.work(Plan(at, at % 2 == 0))
        except Killed:
            killed = True
            b.work()
        assert [i for i, _ in ids(b, "t")] == [1, 5, 6], f"killed at {at}"
        assert b.cp.reports[-1][0]["removed"] == 2
        b.clean()
    assert at > 10
