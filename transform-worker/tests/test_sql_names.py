"""Names from the source are only names, whatever they hold, and there are no passwords in the code."""
import os
import subprocess
import sys
import uuid
from pathlib import Path

import psycopg2
import pytest

from loader import CDCTransformTask
from sql_names import as_before, pg_name

HERE = Path(__file__).resolve().parents[1]
DATABASE = os.environ.get("TEST_DATABASE_URL")
live = pytest.mark.skipif(not DATABASE, reason="TEST_DATABASE_URL is not set")
ODD = 'v TEXT); DROP TABLE "canary"; --'
PERCENT = '50% "off"'


def test_quoting():
    assert pg_name("a", 'b"c') == '"a"."b""c"' and pg_name("", "t") == pg_name(None, "t") == '"t"'
    assert [as_before(n) for n in ("Orders", "Order Id", "a$1", "É")] == ["orders", "Order Id", "a$1", "É"]


@pytest.fixture
def db():
    schema = "Names_" + uuid.uuid4().hex[:8]
    conn = psycopg2.connect(DATABASE)
    conn.autocommit = True
    with conn.cursor() as cur:
        cur.execute(f"create schema {schema}")  # in small letters, as the older writer made it
        cur.execute(f"create table {schema}.canary (id int)")
        cur.execute(f"set search_path to {schema}")
        yield schema, cur
        cur.execute(f"drop schema {schema} cascade")
    conn.close()


@live
def test_a_column_name_runs_nothing_at_the_destination(db):
    schema, cur = db
    cur.execute(f"create table orders (id text primary key, {pg_name(ODD)} text, {pg_name(PERCENT)} text)")
    cur.execute("insert into orders values ('1', 'x', 'y'), ('2', null, 'z')")
    object.__new__(CDCTransformTask)._upsert([{"Id": "1", ODD: "new", PERCENT: "%s"}], ["2"], DATABASE, schema, "Orders", "Id")
    cur.execute("select * from orders")
    assert [d.name for d in cur.description] == ["id", ODD, PERCENT] and cur.fetchall() == [("1", "new", "%s")]
    cur.execute("select count(*) from canary")


def test_the_committer_has_no_default_passwords():
    env = {k: v for k, v in os.environ.items() if k not in ("METADATA_DB_DSN", "REDIS_URL")}
    out = subprocess.run([sys.executable, "committer_autodiscover.py"], cwd=HERE, env=env, capture_output=True, text=True, timeout=60)
    assert out.returncode != 0 and "METADATA_DB_DSN and REDIS_URL must be set" in out.stderr
