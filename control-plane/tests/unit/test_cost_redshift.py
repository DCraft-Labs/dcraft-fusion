"""The Redshift client against tables of the form that Amazon documents, in a real Postgres. No real cluster."""
import threading
import time
from datetime import datetime, timedelta, timezone

import psycopg2
import pytest

from app.services.platform import cost_sources
from app.services.platform.cost_client import SourceError
from app.services.platform.cost_redshift import Redshift
from app.utils.crypto import encrypt_secret

from cost_db import URL, needs_db

HOUR = datetime(2026, 12, 20, 10, tzinfo=timezone.utc)
SCHEMA = """
DROP SCHEMA IF EXISTS fake_redshift CASCADE; CREATE SCHEMA fake_redshift; SET search_path TO fake_redshift, public;
CREATE TABLE sys_query_history (user_id int, query_id bigint, query_label char(320), session_id int, database_name char(128),
  query_type char(32), status char(10), start_time timestamp, end_time timestamp, elapsed_time bigint, queue_time bigint,
  execution_time bigint, query_text char(4000));
CREATE TABLE sys_query_detail (query_id bigint, step_id int, step_name text, start_time timestamp, input_bytes bigint);
CREATE TABLE stv_slices (node int, slice int);
CREATE TABLE sys_serverless_usage (start_time timestamp, end_time timestamp, charged_seconds bigint, compute_capacity float);
INSERT INTO stv_slices VALUES (0,0),(0,1),(1,2),(1,3);
"""
CONFIG = {"host": "sales.123.eu-west-1.redshift.amazonaws.com", "database": "dev", "username": "ops"}


def add(cur, query_id, start, seconds, kind="SELECT", status="success", user=10, label="default", session=1):
    end = None if status == "running" else start + timedelta(seconds=seconds)
    cur.execute("INSERT INTO sys_query_history VALUES (%s,%s,%s,%s,'dev',%s,%s,%s,%s,%s,2000000,%s,'select 1')", (
        user, query_id, label, session, kind, status, start.replace(tzinfo=None), end and end.replace(tzinfo=None),
        int(seconds * 1e6), int(seconds * 1e6)))
    cur.execute("INSERT INTO sys_query_detail VALUES (%s,1,'scan',%s,700),(%s,2,'scan',%s,300),(%s,-1,'scan',%s,1000),(%s,3,'hash',%s,50)",
                (query_id, start.replace(tzinfo=None)) * 4)


@pytest.fixture
def cluster(monkeypatch):
    plain = URL.replace("+psycopg2", "")
    made = psycopg2.connect(plain)
    made.autocommit = True
    cur = made.cursor()
    cur.execute(SCHEMA)

    def connect(self):
        c = psycopg2.connect(plain, options="-c search_path=fake_redshift,public")
        c.autocommit = True
        return c
    monkeypatch.setattr(Redshift, "_connect", connect)
    yield cur
    cur.execute("DROP SCHEMA fake_redshift CASCADE")
    made.close()


def read(engine, since=HOUR - timedelta(minutes=30)):
    with cost_sources.connect(engine, CONFIG) as c:
        return {q.external_id: q for page in c.history(since) for q in page}, c


@needs_db
def test_history_of_a_cluster(cluster):
    add(cluster, 1, HOUR, 1800, label="reports")
    add(cluster, 2, HOUR, 900, status="failed")
    add(cluster, 3, HOUR, 5, kind="UTILITY")
    add(cluster, 4, HOUR, 5, user=1)
    found, _ = read("redshift")
    assert set(found) == {"1", "2"}
    q = found["1"]
    assert (q.started_at, q.duration_ms, q.bytes_scanned, q.tag, q.place, q.failed) == (HOUR, 1_800_000, 1000, "reports", "sales", False)
    # Two nodes for half an hour. What no query used stays unused, and is not put on the queries.
    assert q.units == pytest.approx(1.0) and found["2"].units == pytest.approx(0.5) and found["2"].failed


@needs_db
def test_a_busy_cluster_is_shared_out_once(cluster):
    for i in range(1, 5):
        add(cluster, i, HOUR, 3500)
    found, _ = read("redshift")
    assert sum(q.units for q in found.values()) == pytest.approx(2.0)  # two nodes, one hour


@needs_db
def test_a_long_query_alone_gets_all_its_hours(cluster):
    add(cluster, 1, HOUR, 9000)
    assert read("redshift")[0]["1"].units == pytest.approx(5.0)


@needs_db
def test_serverless_shares_what_was_charged(cluster):
    add(cluster, 1, HOUR, 30)
    add(cluster, 2, HOUR, 90)
    cluster.execute("INSERT INTO sys_serverless_usage VALUES (%s,%s,14400,32)", (HOUR.replace(tzinfo=None), (HOUR + timedelta(minutes=5)).replace(tzinfo=None)))
    found, c = read("redshift_serverless")
    assert (found["1"].units, found["2"].units, c.notes) == (pytest.approx(1.0), pytest.approx(3.0), [])


@needs_db
def test_serverless_without_the_right_says_why_there_is_no_cost(cluster):
    add(cluster, 1, HOUR, 30)
    found, c = read("redshift_serverless")
    assert found["1"].units is None and "superuser" in c.notes[0]


@needs_db
def test_pages(cluster, monkeypatch):
    monkeypatch.setattr("app.services.platform.cost_redshift.PAGE", 2)
    monkeypatch.setattr("app.services.platform.cost_redshift._HISTORY", __import__(
        "app.services.platform.cost_redshift", fromlist=["x"])._HISTORY.replace("LIMIT 2000", "LIMIT 2"))
    for i in range(5):
        add(cluster, i, HOUR + timedelta(milliseconds=i // 2), 1)
    assert len(read("redshift")[0]) == 5


@needs_db
def test_running_queries_are_seen_and_stopped(cluster):
    other = psycopg2.connect(URL.replace("+psycopg2", ""))
    pid, ended = other.get_backend_pid(), []

    def work():
        try:
            other.cursor().execute("SELECT pg_sleep(20)")
        except psycopg2.Error as exc:
            ended.append(exc.pgcode)
    thread = threading.Thread(target=work)
    thread.start()
    try:
        time.sleep(0.3)
        add(cluster, 7, datetime.now(timezone.utc) - timedelta(seconds=60), 60, status="running", session=pid)
        with cost_sources.connect("redshift", CONFIG) as c:
            (q,) = c.running()
            assert q.reads and q.units_per_hour == 2 and 55_000 < q.running_ms < 62_000 and q.bytes_scanned == 1000
            q.external_id = "8"  # the session has gone on to another query: it must live
            c.cancel(q, "over")
            assert thread.is_alive()
            q.external_id = "7"
            c.cancel(q, "over")
        thread.join(5)
        assert ended == ["57014"]
    finally:
        other.close()


@needs_db
def test_own_limit_is_that_of_the_login_and_not_ours(cluster):
    with cost_sources.connect("redshift", CONFIG) as c:
        c.running()
        assert [l.on for l in c.own_limits()] == [False]


@needs_db
def test_an_error_does_not_quote_the_query(cluster):
    cluster.execute("DROP TABLE sys_query_history")
    with pytest.raises(SourceError) as failed:
        read("redshift")
    assert str(failed.value) == "Redshift did not answer the question (42P01)"


def test_addresses_of_this_installation_are_refused():
    config = {**CONFIG, "host": "169.254.169.254", "password_encrypted": encrypt_secret("x")}
    with cost_sources.connect("redshift", config) as c, pytest.raises(SourceError) as refused:
        c.running()
    assert not refused.value.retry and "not allowed" in str(refused.value)
