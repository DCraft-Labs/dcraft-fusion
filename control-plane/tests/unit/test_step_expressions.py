"""The first of the walls around what customers write into a step. The writers check the same cases with DuckDB's own parser."""
import json
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi import HTTPException

from app.api.connections import _refuse_lost_steps
from app.connectors import expressions
from app.connectors.steps import refused

ROOT = Path(__file__).resolve().parents[3]
CASES = json.loads((ROOT / "tests/data/step_expressions.json").read_text())


def test_the_same_cases_as_the_writers():
    assert len(CASES["allowed"]) > 100 and len(CASES["refused"]) > 60
    assert {text: why for text in CASES["allowed"] if (why := expressions.refused(text))} == {}
    assert [text for text in CASES["refused"] if not expressions.refused(text)] == []


def test_all_services_have_the_same_list():
    lists = {(ROOT / place / "expression_functions.json").read_text() for place in ("control-plane/app/connectors", "transform-worker", "cdc-sink-go")}
    assert len(lists) == 1


@pytest.mark.parametrize("word", ["at", "by", "lambda", "unpack"])
def test_words_that_duckdb_1_4_reserves(word):
    assert expressions.refused(f"upper({word})")
    assert expressions.refused(f'upper("{word}")') is None and expressions.refused("ts AT TIME ZONE 'UTC'") is None


@pytest.mark.parametrize("kind", ["iceberg", "postgres", "postgresql", "clickhouse", "mysql"])
@pytest.mark.parametrize("step", [
    {"type": "expression", "expression": "\"sniff_csv\"('/proc/self/environ')"},
    {"type": "math_op", "column": "a", "expression": "(SELECT 1)"},
    {"type": "expression", "expression": "1); COPY (SELECT 1) TO '/x'; SELECT (1"},
    {"type": "expression", "expression": "\"getenv\"('X')"},
    {"type": "expression"},
])
def test_no_destination_takes_them(kind, step):
    destination = SimpleNamespace(connector_definition=SimpleNamespace(connector_type=kind))
    with pytest.raises(HTTPException) as told:
        _refuse_lost_steps(destination, {"transforms": [{"type": "mask", "column": "b"}, step]})
    assert told.value.status_code == 422 and "step 2" in told.value.detail
    _refuse_lost_steps(destination, {"transforms": [{"type": "expression", "expression": "upper(\"my col\")"}, {"type": "math_op", "column": "a"}]})


def test_the_lake_keeps_its_own_kinds_of_steps():
    destination = SimpleNamespace(connector_definition=SimpleNamespace(connector_type="iceberg"))
    _refuse_lost_steps(destination, {"transforms": [{"type": "json_flatten_child", "column": "a"}, {"type": "math", "column": "a", "expression": "a + 1"}]})
    with pytest.raises(HTTPException):
        _refuse_lost_steps(destination, {"transforms": [{"type": "math", "column": "a", "expression": "getenv('X')"}]})


def test_the_connect_service_knows_fewer_functions():
    assert refused([{"type": "expression", "expression": "coalesce(upper(a), 'x (y')"}]) is None
    assert "md5 is not supported" in refused([{"type": "expression", "expression": "md5(a)"}])
