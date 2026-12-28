"""What the steps give must not change with a new DuckDB without anybody noticing. The lake writer and the connect service
compare themselves with the same file, so all three give the same."""
import importlib.util
import json
import os
import sys
from pathlib import Path

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
pytest.importorskip("duckdb")
pytest.importorskip("pyarrow")

from engine import DuckDBTransformEngine  # noqa: E402

DATA = next((p / "platform-go/internal/connect/steps/testdata" for p in Path(__file__).resolve().parents if (p / "platform-go").is_dir()), None)


@pytest.mark.skipif(DATA is None, reason="only this folder is here")
def test_the_recorded_results(monkeypatch):
    monkeypatch.setenv("DUCKDB_THREADS", "1")
    spec = importlib.util.spec_from_file_location("make", DATA / "make.py")
    make = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(make)
    recorded = json.loads((DATA / "python.json").read_text())["cases"]
    assert len(recorded) > 1000
    different = []
    for case in recorded:
        if case["refused"]:  # some of them, like now(), give something else each time
            continue
        wanted = [row for row in case["out"] if row is not None]
        rows = [row for row, out in zip(case["rows"], case["out"]) if out is not None]
        if not rows:
            continue
        got = make.run({**case, "rows": rows})
        if json.loads(json.dumps(got["out"])) != wanted or got["types"] != case["types"]:
            different.append(case["steps"])
    assert different == []


def test_a_text_with_an_offset_becomes_utc():
    """DuckDB before 1.1 did this in every cast. Later ones drop the offset, which moves the time without a word."""
    row = {"id": 1, "t": "2026-12-24T10:15:30+05:30", "j": '{"t": "2026-12-24 10:15:30+02"}', "plain": "2026-12-24 10:15:30", "zero": 0}
    out = DuckDBTransformEngine().execute_pipeline([row], [
        {"type": "cast", "column": "t", "to_type": "timestamp", "output_column": "a"}, {"type": "json_extract", "column": "j", "path": "$.t", "output_type": "timestamp", "output_column": "b"},
        {"type": "json_flatten_inline", "column": "j", "json_schema": {"t": "timestamp"}, "output_columns": {"t": "c"}}, {"type": "date_op", "column": "t", "operation": "hour", "output_column": "d"},
        {"type": "expression", "expression": "upper(t)", "output_type": "timestamp", "output_column": "e"}, {"type": "date_op", "column": "plain", "operation": "hour", "output_column": "f"},
        {"type": "date_op", "column": "plain", "operation": "date_diff", "extra": {"unit": "minute", "other": "t"}, "output_column": "g"}, {"type": "cast", "column": "t", "to_type": "timestamp"}])[0][0]
    assert [str(out[k]) for k in "abcdefgt"] == ["2026-12-24 04:45:30", "2026-12-24 08:15:30", "2026-12-24 08:15:30", "4", "2026-12-24 04:45:30", "10", "330", "2026-12-24 04:45:30"]


def test_a_division_by_zero_is_empty():
    out = DuckDBTransformEngine().execute_pipeline([{"id": 1, "n": 5, "zero": 0}], [
        {"type": "math_op", "column": "n", "expression": "n / zero", "output_column": "a"}, {"type": "expression", "expression": "CAST(n / zero AS INTEGER)", "output_column": "b"}])[0][0]
    assert (out["a"], out["b"]) == (None, None)


def test_columns_that_are_words_of_sql():
    """DuckDB 1.4 reserves at, by, lambda and unpack, which older versions took for names."""
    row = {"id": 1, "at": "2026-01-02 03:04:05", "by": " ann ", "order": "7"}
    out = DuckDBTransformEngine().execute_pipeline([row], [
        {"type": "date_op", "column": "at", "operation": "year"}, {"type": "string_op", "column": "by", "op": "trim"}, {"type": "cast", "column": "order", "to_type": "long"},
        {"type": "math_op", "column": "order", "output_column": "select"}, {"type": "expression", "expression": 'upper("by")', "output_column": "lambda"}])[0][0]
    assert (out["at_year"], out["by"], out["select"], out["lambda"]) == ("2026", "ann", 7, "ANN")
