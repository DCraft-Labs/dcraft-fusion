"""What a customer writes into a step reads no file, no setting and nothing of another customer."""
import json
import os
import sys
import time
from pathlib import Path

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
duckdb = pytest.importorskip("duckdb")
pytest.importorskip("pyarrow")
pytest.importorskip("psycopg2")

import sandbox  # noqa: E402
from engine import DuckDBTransformEngine  # noqa: E402
from postgres_steps import Steps, StepsWrong  # noqa: E402

CANARY = "CANARY-77"
HERE = Path(__file__).resolve()
CASES = next((p / "tests/data/step_expressions.json" for p in HERE.parents if (p / "tests/data/step_expressions.json").exists()), None)
NOT_IN_THIS_VERSION = {"a in l"} if duckdb.__version__.startswith("0.") else set()
ROW = {"id": 1, "mail": "a@x.test"}
FORMS = [
    {"type": "expression", "expression": 0, "output_column": "z"}, {"type": "expression", "expression": "mail", "output_column": 0},
    {"type": "math_op", "column": "mail", "expression": 0, "output_column": "z", "output_type": "string"}, {"type": "math_op", "column": 0, "output_column": "z"},
    {"type": "cast", "column": 0, "to_type": "string", "output_column": "z"}, {"type": "cast", "column": "mail", "to_type": 0, "output_column": "z"},
    {"type": "cast", "column": "mail", "to_type": "string", "output_column": 0},
    {"type": "string_op", "column": "mail", "op": "replace", "params": {"from": 0}, "output_column": "z"}, {"type": "string_op", "column": 0, "op": "upper"},
    {"type": "string_op", "column": 0, "op": "reverse"}, {"type": "string_op", "column": "mail", "op": "lpad", "params": {"length": 9, "pad": 0}},
    {"type": "date_op", "column": "at", "operation": "date_add", "extra": {"unit": 0}, "output_column": "z"},
    {"type": "date_op", "column": "at", "operation": "date_add", "extra": {"value": 0}, "output_column": "z"},
    {"type": "date_op", "column": "at", "operation": "date_format", "extra": {"format": 0}, "output_column": "z"},
    {"type": "date_op", "column": "at", "operation": "date_diff", "extra": {"other": 0}, "output_column": "z"},
    {"type": "date_op", "column": "at", "operation": "date_diff", "extra": {"unit": 0}, "output_column": "z"},
    {"type": "json_extract", "column": "mail", "path": 0, "output_column": "z"}, {"type": "json_extract", "column": 0, "path": "$.a"},
    {"type": "json_flatten_inline", "column": "mail", "json_schema": {"a": "string"}, "output_columns": {"a": 0}},
    {"type": "json_flatten_child", "column": "mail", "parent_pk": 0}, {"type": "json_flatten_child", "column": 0},
    {"type": "mask", "column": 0, "output_column": "z"}, {"type": "mask", "column": "mail", "strategy": "last4", "output_column": 0},
    {"type": "udf", "function": 0},
]


def filled(form, attack):
    if isinstance(form, dict):
        return {k: filled(v, attack) for k, v in form.items()}
    return attack if form == 0 else form


@pytest.fixture()
def conn():
    with sandbox.engine(1, "200MB") as conn:
        yield conn


@pytest.mark.skipif(CASES is None, reason="only this folder is here")
def test_the_same_expressions_as_everywhere(conn):
    cases = json.loads(CASES.read_text())
    assert len(cases["allowed"]) > 100 and len(cases["refused"]) > 60
    for text in set(cases["allowed"]) - NOT_IN_THIS_VERSION:
        assert sandbox.checked(conn, text) == f"({text}\n)"
    for text in cases["refused"]:
        with pytest.raises(sandbox.ExpressionRefused):
            print(text[:80], sandbox.checked(conn, text))


@pytest.mark.skipif(CASES is None, reason="only this folder is here")
def test_all_services_have_the_same_list():
    root = CASES.parents[2]
    lists = [(root / place / "expression_functions.json").read_text() for place in ("control-plane/app/connectors", "transform-worker", "cdc-sink-go")]
    assert lists[0] == lists[1] == lists[2]


def attacks(folder):
    file, out = folder / "a.csv", folder / "out.csv"
    file.write_text(f"{CANARY},b\n1,2\n")
    return out, [
        f"(SELECT content FROM read_text('{file}'))", f"(SELECT CAST(Columns AS VARCHAR) FROM sniff_csv('{file}'))", f"\"read_text\"('{file}')",
        f"1); COPY (SELECT 1) TO '{out}'; SELECT (1", f"mail') || (SELECT CAST(Columns AS VARCHAR) FROM sniff_csv('{file}')) || ('",
        f'x" || (SELECT content FROM read_text(\'{file}\')) || "', f"DAY || (SELECT CAST(Columns AS VARCHAR) FROM sniff_csv('{file}'))",
        "1); CREATE OR REPLACE MACRO sha256(x) AS x; UPDATE staging SET mail = (mail",
    ]


@pytest.mark.parametrize("form", FORMS, ids=lambda f: f["type"])
def test_no_field_of_a_step_reads_a_file(form, tmp_path):
    out, texts = attacks(tmp_path)
    row = {**ROW, "at": "2026-01-01"}
    old, new = DuckDBTransformEngine(), Steps(DuckDBTransformEngine().STEP_HANDLERS, threads=1, memory="200MB")
    for text in texts:
        for run in (lambda s: old.execute_pipeline([dict(row)], [s]), lambda s: new.run([s], ["id"], {("1",): row}, {"id": "bigint", "mail": "text", "at": "text"})):
            try:
                result = str(run(filled(form, text)))
            except (StepsWrong, ValueError, duckdb.Error) as exc:
                assert CANARY not in str(exc)
            else:
                assert CANARY not in result
    assert not out.exists()


def test_the_engine_itself_is_locked(conn, tmp_path):
    """Without the check of the expression."""
    file = tmp_path / "a.csv"
    file.write_text(f"{CANARY}\n1\n")
    for sql in (f"SELECT * FROM read_text('{file}')", f"SELECT * FROM sniff_csv('{file}')", f"SELECT * FROM read_csv_auto('{file}')", f"SELECT * FROM '{file}'",
                f"SELECT * FROM read_blob('{file}')", f"SELECT * FROM glob('{tmp_path}/*')", f"ATTACH '{file}.db'", f"COPY (SELECT 1) TO '{file}'", f"EXPORT DATABASE '{tmp_path}/x'", "INSTALL httpfs", "LOAD httpfs", "SELECT getenv('HOME')",
                "SET enable_external_access = true", "SET disabled_filesystems = ''", "SET lock_configuration = false", "SET memory_limit = '90GB'", "SET temp_directory = '/tmp'"):
        with pytest.raises(duckdb.Error):
            print(sql.replace(str(file), "FILE"), conn.execute(sql).fetchall())
    assert file.read_text().startswith(CANARY)


def test_a_run_finds_nothing_of_another_run():
    old, new = DuckDBTransformEngine(), Steps(DuckDBTransformEngine().STEP_HANDLERS, threads=1, memory="200MB")

    def leave(conn, step):
        conn.execute("CREATE TABLE left_here AS SELECT 'other customer' AS x")
        conn.execute("CREATE MACRO sha256(x) AS x")

    def look(conn, step):
        assert conn.execute("SELECT count(*) FROM duckdb_tables() WHERE table_name = 'left_here'").fetchone()[0] == 0

    for handlers, run in ((old.STEP_HANDLERS, lambda s: old.execute_pipeline([dict(ROW)], s)[0][0]),
                          (new._handlers, lambda s: new.run(s, ["id"], {("1",): ROW}, {"id": "bigint", "mail": "text"}).rows[("1",)])):
        handlers.update(leave=leave, look=look)
        run([{"type": "leave"}])
        assert len(run([{"type": "look"}, {"type": "mask", "column": "mail", "strategy": "hash"}])["mail"]) == 64


def test_what_a_new_engine_costs():
    started = time.perf_counter()
    for _ in range(50):
        with sandbox.engine(2, "200MB"):
            pass
    each = (time.perf_counter() - started) / 50
    print(f"{each * 1000:.1f} ms")
    assert each < 0.1
