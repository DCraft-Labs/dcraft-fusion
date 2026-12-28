"""Transform steps on the way to a real PostgreSQL. Needs what test_postgres_reload.py needs, and DuckDB."""
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(__file__))
pytest.importorskip("duckdb")
pytest.importorskip("pyarrow")
pytest.importorskip("psycopg2")

import postgres_events as events  # noqa: E402
from engine import DuckDBTransformEngine  # noqa: E402
from postgres_steps import Steps  # noqa: E402
from test_postgres_reload import b, real  # noqa: E402,F401


def send(b, steps, *rows):  # noqa: F811
    events_ = [{"op": "INSERT", "pos": [i, 0, 0], "pk": {"id": r["id"], "Part": "x"}, "after": {"Part": "x", **r}} for i, r in enumerate(rows)]
    b.r.xadd(events.STREAM_KEY_PREFIX + "c", {"task": json.dumps({
        "format": 2, "type": "cdc_transform", "connection_id": "c", "epoch": 1, "ts": 5, "source_schema": "s", "source_table": "t", "dest_schema": "re load", "dest_table": "t",
        "schema_id": 7, "primary_keys": ["id", "Part"], "transform_steps": steps, "snapshot": False, "events": events_})})


@pytest.fixture
def d(b):  # noqa: F811
    one = events.Delivery("c", b.r, b.cp, Steps(DuckDBTransformEngine().STEP_HANDLERS, threads=1, memory="200MB"), None)
    yield one
    one.close()


@real
def test_an_empty_masked_column_and_a_row_that_does_not_work(b, d):  # noqa: F811
    mask = [{"type": "mask", "column": "v", "strategy": "last4"}]
    send(b, mask, {"id": 1, "v": "1234567", "n": 1}, {"id": 2, "v": None, "n": None})
    d.run(lambda: False)
    send(b, mask, {"id": 3, "v": None, "n": 1})
    d.run(lambda: False)
    assert d.failures == 0 and b.sql('SELECT id, v, n FROM "re load".t ORDER BY id') == [(1, "***4567", 1), (2, None, None), (3, None, 1)]
    send(b, [{"type": "math_op", "column": "n", "expression": "CAST(v AS INTEGER)", "output_type": "int"}], {"id": 4, "v": "8"}, {"id": 5, "v": "private"}, {"id": 6, "v": "9"})
    d.run(lambda: False)
    assert d.failures == 0 and b.sql('SELECT id, n FROM "re load".t WHERE id > 3 ORDER BY id') == [(4, 8), (6, 9)]
    (_, letter), = b.r.xrange("fusion:connect:dead:c")
    assert "step 1 (math_op on n)" in letter["reason"] and "private" not in letter["reason"]


@real
def test_wrong_steps_write_nothing_and_tell(b, d):  # noqa: F811
    send(b, [{"type": "mask", "column": "gone", "strategy": "hash"}], {"id": 1, "v": "a", "n": 1})
    d.run(lambda: False)
    d.run(lambda: False)
    assert d.failures == 2 and b.cp.alerts == ["connect_write_failed"]
    assert b.sql("""SELECT to_regclass('"re load".t')""") == [(None,)] and b.r.xpending(events.STREAM_KEY_PREFIX + "c", events.CONSUMER_GROUP)["pending"] == 1


@real
def test_a_child_table_is_not_dropped_silently(b, d):  # noqa: F811
    steps = [{"type": "json_flatten_child", "column": "doc", "child_table": "lines", "parent_pk": "id"}]
    for number in (1, 2):
        send(b, steps, {"id": number, "v": "a", "doc": '[{"a": 1}]'})
        d.run(lambda: False)
    assert d.failures == 0 and b.sql('SELECT count(*) FROM "re load".t') == [(2,)]
    assert b.cp.alerts == ["transform_without_effect"]
