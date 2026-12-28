"""Warnings before a source deletes log that was not read, the limit for the log of a slot, and how gently a source is read."""
import time

import psycopg2
import pytest
from sqlalchemy import text

from app.services.platform import capture_logs as logs, capture_server, capture_slot_limit, capture_slots
from capture_db import URL, itself_as_source, needs_db, world  # noqa: F401 - world is a fixture

HOUR, GB = 3600, 1024 ** 3


def report(world, source, hours_ago, **body):  # noqa: F811
    done = world.http.post(f"/internal/sources/{source}/log-status", json={"read_until_ms": int((time.time() - hours_ago * HOUR) * 1000), **body})
    assert done.status_code == 202, done.text


def measure(world, source):  # noqa: F811
    world.db.rollback()
    logs.measure(world.db, source)
    return world.all("SELECT severity, message, resolved, resolution_notes FROM alerts WHERE alert_type = 'source_log_runs_out' ORDER BY created_at")


@needs_db
def test_it_warns_before_the_log_is_deleted_and_ends_the_warning(world):
    source = world.source("sqlserver")
    world.connection(source, world.destination())
    report(world, source, 0, kept_seconds=72 * HOUR, note="Keep it longer like this.")
    assert measure(world, source) == []
    report(world, source, 48, kept_seconds=72 * HOUR, note="Keep it longer like this.")
    (alert,) = measure(world, source)
    assert alert.severity == "warning" and "In 23 hours the source deletes changes that were not read yet" in alert.message, alert.message
    assert alert.message.endswith("Keep it longer like this.")
    report(world, source, 70, kept_seconds=72 * HOUR)
    (alert,) = measure(world, source)
    assert alert.severity == "critical", "the same alert, more urgent"
    report(world, source, 80, kept_seconds=72 * HOUR)
    assert "are probably deleted" in measure(world, source)[0].message
    report(world, source, 1, kept_seconds=72 * HOUR)
    (alert,) = measure(world, source)
    assert alert.resolved and alert.resolution_notes == "There is enough time again"


@needs_db
def test_the_time_runs_on_when_nobody_reads(world, monkeypatch):
    source = world.source("mysql")
    world.connection(source, world.destination(), status="paused")
    monkeypatch.setattr(logs, "_of_mysql", lambda _s: logs.Kept(10 * HOUR, ""))
    report(world, source, 9)
    (alert,) = measure(world, source)
    assert "No connection of this source is active" in alert.message

    def fails(_source):
        raise RuntimeError("password=secret")

    monkeypatch.setattr(logs, "_of_mysql", fails)
    assert not measure(world, source)[0].resolved, "what was measured before still counts"
    world.db.execute(text("UPDATE connections SET is_deleted = true"))
    world.db.commit()
    assert measure(world, source)[0].resolved


@needs_db
def test_what_cannot_be_asked_is_said(world, monkeypatch):
    source = world.source("mongodb")
    world.connection(source, world.destination())

    def fails(_source):
        raise RuntimeError("password=secret")

    monkeypatch.setattr(logs, "_of_mongodb", fails)
    report(world, source, 100)
    assert measure(world, source) == []
    shown = world.http.get(f"/capture/sources/{source}/reading").json()
    assert shown["log"].startswith("It is not known how long") and "secret" not in str(shown)


@pytest.mark.parametrize("found, managed, hours", [
    ({"binlog_expire_logs_seconds": "7200", "expire_logs_days": "0", "version": "8.4.0"}, None, 2),
    ({"expire_logs_days": "2.5", "version": "10.6-MariaDB"}, None, 60),
    ({"binlog_expire_logs_seconds": "0", "expire_logs_days": "0"}, None, None),
    ({"binlog_expire_logs_seconds": "2592000"}, ("24",), 24),
    ({"binlog_expire_logs_seconds": "2592000"}, (None,), 0),  # Amazon RDS deletes it as soon as it can
])
def test_how_long_mysql_keeps_its_log(found, managed, hours):
    assert logs.mysql_keeps(found, managed).seconds == (None if hours is None else hours * HOUR)


@needs_db
def test_settings_reach_the_worker(world):
    source = world.source("mysql")
    world.connection(source, world.destination())
    url = f"/capture/sources/{source}/reading"
    assert world.assigned(source)["page_pause_ms"] == 0 and world.assigned(source)["slow_page_ms"] is None
    done = world.http.put(url, json={"page_pause_ms": 200, "slow_page_ms": 3000})
    assert done.status_code == 200 and done.json()["page_pause_ms"] == 200, done.text
    assert (world.assigned(source)["page_pause_ms"], world.assigned(source)["slow_page_ms"]) == (200, 3000)
    refused = world.http.put(url, json={"slot_limit_bytes": 5 * GB})
    assert refused.status_code == 422 and "Only PostgreSQL" in refused.json()["detail"]
    assert world.http.put(url, json={"page_pause_ms": -1}).status_code == 422


@pytest.fixture
def slot(world, monkeypatch):
    """The test database as a source, with the slot that a worker would have made."""
    source = itself_as_source(world, monkeypatch)
    name = capture_server.slots_of(source)[0].name
    with psycopg2.connect(URL) as server, server.cursor() as cur:
        cur.execute("SHOW wal_level")
        if cur.fetchone()[0] != "logical":
            pytest.skip("the test database needs wal_level = logical")
        cur.execute("SELECT pg_create_logical_replication_slot(%s, 'pgoutput')", (name,))
        server.commit()
        yield source, name
        cur.execute("SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = %s", (name,))
    server.close()


def exists(world, name):  # noqa: F811
    return bool(world.all("SELECT 1 FROM pg_replication_slots WHERE slot_name = :n", n=name))


def look(world, source):  # noqa: F811
    world.db.rollback()
    capture_slots.measure(world.db, source)
    capture_slot_limit.enforce(world.db, source)


@needs_db
def test_a_slot_is_given_up_over_its_limit_and_only_then(world, slot):
    source, name = slot
    conn, _ = world.connection(source, world.destination())
    look(world, source)
    assert exists(world, name), "without a limit nothing is given up"
    assert world.http.put(f"/capture/sources/{source}/reading", json={"slot_limit_bytes": 2 * GB}).status_code == 200
    look(world, source)
    assert exists(world, name), "it holds less than the limit"

    world.db.execute(text("UPDATE capture_source_settings SET slot_limit_bytes = 1"))
    world.db.execute(text("SELECT pg_logical_emit_message(false, 'test', repeat('x', 1000))"))
    world.db.commit()
    look(world, source)
    assert not exists(world, name)
    assert world.all("SELECT status FROM connections WHERE connection_id = :c", c=conn) == [("paused",)], "so that nothing makes it anew"
    (alert,) = world.all("SELECT message, severity, resolved FROM alerts WHERE alert_type = 'replication_slot_given_up'")
    assert alert.severity == "critical" and not alert.resolved and "all tables are loaded again" in alert.message
    assert world.http.get(f"/capture/sources/{source}/reading").json()["given_up_at"]

    world.db.execute(text("UPDATE connections SET status = 'active'"))
    world.db.commit()
    assert world.assigned(source)["dropped_slots"].keys() == {name}, "the worker then loads everything again"
    world.db.execute(text("UPDATE capture_source_settings SET slot_limit_bytes = NULL"))
    world.db.commit()
    world.db.execute(text("SELECT pg_create_logical_replication_slot(:n, 'pgoutput')"), {"n": name})
    world.db.commit()
    look(world, source)
    assert exists(world, name)
    assert world.all("SELECT resolved FROM alerts WHERE alert_type = 'replication_slot_given_up'") == [(True,)]
    assert world.http.get(f"/capture/sources/{source}/reading").json()["given_up_at"] is None
