"""The preview of transform steps for PostgreSQL destinations."""
import json
import os
import sys
import threading
import time

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
pytest.importorskip("psycopg2")
pytest.importorskip("duckdb")
pytest.importorskip("pyarrow")
redis = pytest.importorskip("redis")

import postgres_preview  # noqa: E402
from engine import DuckDBTransformEngine  # noqa: E402
from postgres_steps import Steps  # noqa: E402

HANDLERS = DuckDBTransformEngine().STEP_HANDLERS
QUESTION = {"columns": [{"name": "id", "type": "long"}, {"name": "at", "type": "timestamptz"}, {"name": "price", "type": "decimal", "precision": 5, "scale": 2},
                        {"name": "mail", "type": "string"}, {"name": "doc", "type": "struct"}],
            "keys": ["id"], "steps": [{"type": "mask", "column": "mail", "strategy": "hash"}, {"type": "cast", "column": "price", "to_type": "double"},
                                      {"type": "date_op", "column": "at", "operation": "year"}],
            "rows": [{"id": 1, "at": "2026-01-02T03:04:05.000000Z", "price": "1.50", "mail": "a@b.c", "doc": {"a": 1}}, {"id": 1, "price": "many", "mail": None}, {"price": "3"}]}


def test_preview():
    steps = Steps(HANDLERS, threads=1, memory="200MB")
    out = json.loads(json.dumps(postgres_preview.preview(steps, QUESTION)))
    one, two, three = out["rows"]
    assert one["before"]["mail"] == "a@b.c" and len(one["after"]["mail"]) == 64 and one["after"]["price"] == 1.5 and one["before"]["doc"] == one["after"]["doc"]
    assert "step 2 (cast on price)" in two["error"] and "many" not in two["error"] and "after" not in two and "key" in three["error"]
    kinds = {c["name"]: c["type"] for c in out["columns"]}
    assert kinds["price"] == "double precision" and kinds["id"] == "bigint" and kinds["at_year"] and {c["name"]: c["type"] for c in out["columns_in"]}["price"] == "numeric(5,2)"
    same = postgres_preview.preview(steps, {**QUESTION, "steps": []})
    assert same["rows"][0]["before"] == same["rows"][0]["after"]
    assert "nofn" in postgres_preview.preview(steps, {**QUESTION, "steps": [{"type": "expression", "expression": "nofn(1)"}]})["refused"]


def test_steps_that_never_end(monkeypatch):
    def slow(conn, step):
        conn.execute("SELECT count(*) FROM range(1000000000) a, range(1000000) b WHERE a.range % 7 = b.range % 3").fetchall()

    monkeypatch.setattr(postgres_preview, "LONGEST", 1.0)
    started = time.monotonic()
    steps = Steps({**HANDLERS, "slow": slow}, threads=1, memory="200MB")
    out = postgres_preview.preview(steps, {**QUESTION, "steps": [{"type": "slow"}]})
    assert "did not finish" in out["refused"] and time.monotonic() - started < 10
    steps.interrupt()  # after the run there is nothing to stop
    assert "after" in postgres_preview.preview(steps, QUESTION)["rows"][0]


@pytest.mark.skipif(not os.getenv("POSTGRES_TEST_REDIS"), reason="POSTGRES_TEST_REDIS is not set")
def test_question_and_answer_in_redis():
    r, stop = redis.Redis.from_url(os.environ["POSTGRES_TEST_REDIS"], decode_responses=True), []
    r.flushdb()
    worker = threading.Thread(target=postgres_preview.serve, args=(r, HANDLERS, lambda: bool(stop)))
    r.rpush(postgres_preview.QUESTIONS, json.dumps({"id": "old", "until": time.time() - 1, **QUESTION}), "nonsense", json.dumps({"id": "broken", "until": time.time() + 9}),
            json.dumps({"id": "a", "until": time.time() + 9, **QUESTION}))
    worker.start()
    try:
        assert len(json.loads(r.blpop(postgres_preview.ANSWER + "a", timeout=9)[1])["rows"]) == 3
        assert "error" in json.loads(r.lindex(postgres_preview.ANSWER + "broken", 0)) and 0 < r.ttl(postgres_preview.ANSWER + "broken") <= 60
        assert not r.exists(postgres_preview.ANSWER + "old")
    finally:
        stop.append(1)
        worker.join()
