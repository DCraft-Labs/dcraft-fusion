"""The transform steps of PostgreSQL destinations, with the real DuckDB of the worker."""
import os
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
pytest.importorskip("psycopg2")
pytest.importorskip("duckdb")
pytest.importorskip("pyarrow")

from engine import DuckDBTransformEngine  # noqa: E402
from postgres_steps import Steps, StepsWrong  # noqa: E402

WANTED = {"id": "bigint", "mail": "text", "n": "integer", "price": "double precision", "ok": "boolean", "doc": "jsonb"}


@pytest.fixture(scope="module")
def steps():
    return Steps(DuckDBTransformEngine().STEP_HANDLERS, threads=1, memory="200MB")


def rows(*list_):
    return {(str(r["id"]),): r for r in list_}


def test_a_column_without_values_does_not_stop_the_writer(steps):
    """One changed row with an empty column is an everyday change."""
    for step in ({"type": "mask", "column": "mail", "strategy": "email"}, {"type": "mask", "column": "mail", "strategy": "last4"},
                 {"type": "string_op", "column": "mail", "operation": "upper"}, {"type": "expression", "expression": "length(mail)", "output_column": "mail"}):
        done = steps.run([step], ["id"], rows({"id": 1, "mail": None}), WANTED)
        assert done.rows[("1",)]["mail"] is None and not done.refused, step


def test_types_do_not_depend_on_the_other_rows(steps):
    more = [{"type": "expression", "expression": "price * 2", "output_column": "twice", "output_type": "double"}]
    for price in (1, 1.5, None):
        done = steps.run(more, ["id"], rows({"id": 1, "price": price, "n": 3, "ok": True, "doc": {"a": [1]}}), WANTED)
        assert done.types == {**WANTED, "price": "double precision", "twice": "double precision"} and not done.refused
        assert done.rows[("1",)]["twice"] == (price and price * 2) and done.rows[("1",)]["doc"] == '{"a": [1]}'


def test_only_the_rows_that_do_not_work_are_refused(steps):
    many = rows(*({"id": i, "mail": "secret text" if i in (3, 40) else str(i)} for i in range(64)))
    done = steps.run([{"type": "string_op", "column": "mail", "operation": "trim"}, {"type": "cast", "column": "mail", "to_type": "int"}], ["id"], many, WANTED)
    assert sorted(done.refused) == [("3",), ("40",)] and len(done.rows) == 62 and done.rows[("5",)]["mail"] == 5
    assert done.refused[("3",)] == "transform step 2 (cast on mail): it does not work on a value of this row"


def test_values_of_another_type(steps):
    done = steps.run([{"type": "math_op", "column": "n", "expression": "n + 1", "output_type": "int"}], ["id"],
                     rows({"id": 1, "n": 1}, {"id": 2, "n": "secret"}, {"id": 3, "n": None}), WANTED)
    assert done.rows[("1",)]["n"] == 2 and done.rows[("3",)]["n"] is None and list(done.refused) == [("2",)]
    assert "secret" not in str(done.refused)


def test_steps_that_are_wrong_stop_the_writer(steps):
    one = rows({"id": 1, "mail": "a"})
    for step, says in (({"type": "expression", "expression": "nofn(mail)", "output_column": "x"}, "nofn"), ({"type": "expression", "expression": "a b (", "output_column": "x"}, "syntax"),
                       ({"type": "cast", "column": "gone", "to_type": "int"}, "gone"), ({"type": "cast"}, "column"), ({"type": "other"}, "other"),
                       ({"type": "expression", "expression": "id + 1", "output_column": "id"}, "key")):
        with pytest.raises(StepsWrong, match=says):
            steps.run([step], ["id"], one, WANTED)


def test_steps_cannot_read_files(steps):
    for text in ("(SELECT max(content) FROM read_text('/etc/hosts'))", "(SELECT count(*) FROM read_csv_auto('/etc/hosts'))"):
        with pytest.raises(StepsWrong):
            steps.run([{"type": "expression", "expression": text, "output_column": "x"}], ["id"], rows({"id": 1}), WANTED)


def test_keys_of_other_types(steps):
    upper = [{"type": "string_op", "column": "mail", "operation": "upper"}]
    for value, kind in ((5, "double precision"), ("2026-01-01T00:00:00.000000", "timestamp"), ({"a": 1}, "jsonb"), ("1.50", "numeric(5,2)")):
        done = steps.run(upper, ["k"], {("x",): {"k": value, "mail": "a"}}, {"k": kind, "mail": "text"})
        assert done.rows[("x",)]["mail"] == "A" and done.types["k"] == kind


def test_names_that_only_the_lake_writer_knew(steps):
    """engine.py stored text for the type "integer", and only trimmed for "reverse". The console offered both."""
    done = steps.run([{"type": "cast", "column": "mail", "to_type": "integer", "output_column": "x"}, {"type": "string_op", "column": "mail", "op": "reverse"}], ["id"],
                     rows({"id": 1, "mail": "12"}), WANTED)
    assert done.rows[("1",)]["x"] == 12 and done.types["x"] == "bigint" and done.rows[("1",)]["mail"] == "21"
    with pytest.raises(StepsWrong, match="flip is not supported"):
        steps.run([{"type": "string_op", "column": "mail", "op": "flip"}], ["id"], rows({"id": 1, "mail": "a"}), WANTED)
