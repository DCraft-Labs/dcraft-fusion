"""Copying once, on a schedule, and only changes: what is accepted, what the workers are told, and when a copy ends."""
import os
from datetime import datetime, timedelta, timezone

import pytest
import redis
from sqlalchemy import text

from app.config import settings
from app.models.connection import Connection
from app.models.source_destination import Source
from app.services.platform import capture_modes as modes, capture_slots, privacy_proof
from capture_db import needs_db, world  # noqa: F401 - world is a fixture

pytestmark = needs_db
REDIS = os.environ.get("CAPTURE_TEST_REDIS_URL", "")
needs_redis = pytest.mark.skipif(not REDIS, reason="CAPTURE_TEST_REDIS_URL is not set")


def put(world, connection, mode, **more):
    return world.http.put(f"/capture/connections/{connection}/mode", json={"copy_mode": mode, **more})


def status_of(world, connection):
    return world.all("SELECT status, initial_load_completed FROM connections WHERE connection_id = :c", c=connection)[0]


def loaded(world, connection):
    world.db.execute(text("UPDATE connections SET initial_load_completed = true WHERE connection_id = :c"), {"c": connection})
    world.db.commit()


def tick(world, waiting):
    with world.maker() as db:
        modes.complete_copied(db, waiting)


def test_a_source_is_read_without_its_log_when_nobody_follows_it(world):
    source = world.source()
    once, _ = world.connection(source, world.destination(), status="draft")
    follower, _ = world.connection(source, world.destination())
    assert put(world, once, "once").status_code == 200
    assert world.http.post(f"/connections/{once}/activate").status_code == 200
    assert world.assigned(source)["follow"] is True
    assert world.http.post(f"/connections/{follower}/pause").status_code == 200
    told = world.assigned(source)
    assert told["follow"] is False and len(told["assigned_tables"]) == 1
    assert put(world, once, "follow").status_code == 200
    told = world.assigned(source)
    assert told["follow"] is True and [r["connection_id"] for r in told["table_reloads"]] == [str(once)], "what was not followed is loaded again"


@needs_redis
def test_a_copy_ends_when_its_rows_are_stored_and_the_next_one_loads_again(world, monkeypatch):
    monkeypatch.setattr(settings, "REDIS_URL", REDIS)
    client = redis.from_url(REDIS, decode_responses=True)
    source = world.source()
    conn, _ = world.connection(source, world.destination(), status="draft")
    put(world, conn, "once", repeat_minutes=1440)
    world.http.post(f"/connections/{conn}/activate")
    world.db.execute(text("UPDATE connections SET initial_load_completed = false"))
    world.db.commit()
    stream, waiting = f"fusion:sink:stream:{conn}", {}
    try:
        client.xadd(stream, {"task": "row"})
        client.xgroup_create(stream, "g", id="0")
        tick(world, waiting)
        assert status_of(world, conn)[0] == "active"
        loaded(world, conn)
        tick(world, waiting)
        assert status_of(world, conn)[0] == "active", "nobody has read the rows"
        (_, [(entry, _)]), = client.xreadgroup("g", "me", {stream: ">"})
        client.xadd(stream, {"task": "a later change"})
        tick(world, waiting)
        assert status_of(world, conn)[0] == "active", "read, but not stored"
        client.xack(stream, "g", entry)
        tick(world, waiting)
        assert status_of(world, conn)[0] == "completed" and waiting == {}
    finally:
        client.delete(stream)
    shown = world.http.get(f"/capture/connections/{conn}/mode").json()
    assert shown["last_copy_at"] and shown["next_copy_at"]
    assert world.assigned(source)["assigned_tables"] == []

    before = {r["tag"] for r in world.assigned(source)["table_reloads"]}
    assert world.http.post(f"/capture/connections/{conn}/copy-again").status_code == 202
    assert world.http.post(f"/capture/connections/{conn}/copy-again").status_code == 409
    told = world.assigned(source)
    assert status_of(world, conn) == ("active", False) and len(told["assigned_tables"]) == 1
    assert {r["tag"] for r in told["table_reloads"]} - before


def test_planned_copies_start_and_say_when_they_cannot(world, monkeypatch):
    conn, _ = world.connection(world.source(), world.destination())
    assert put(world, conn, "once", repeat_minutes=60).json()["message"].startswith("Saved. Changes are no longer followed")
    assert status_of(world, conn)[0] == "completed"
    late = datetime.now(timezone.utc) - timedelta(minutes=90)

    def due():
        world.db.execute(text("UPDATE capture_modes SET next_copy_at = :t"), {"t": late})
        world.db.execute(text("UPDATE connections SET status = 'completed'"))
        world.db.commit()
        with world.maker() as db:
            modes.start_due(db)
        return world.all("SELECT next_copy_at FROM capture_modes")[0][0]

    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "")
    assert due() == late + timedelta(minutes=120), "keeps its minute, and leaves out what was missed"
    assert status_of(world, conn)[0] == "completed"
    assert world.all("SELECT alert_type, resolved FROM alerts") == [("copy_not_started", False)]
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mysql")
    due()
    assert status_of(world, conn) == ("active", False)
    assert world.all("SELECT alert_type, resolved FROM alerts") == [("copy_not_started", True)]
    with world.maker() as db:
        modes.start_due(db)
    assert len(world.all("SELECT 1 FROM capture_table_reloads")) == 1


def test_only_changes_is_told_to_the_worker_with_a_warning(world):
    source = world.source()
    conn, stream = world.connection(source, world.destination(), status="draft")
    answer = put(world, conn, "changes").json()
    assert "are not copied" in answer["warning"]
    world.http.post(f"/connections/{conn}/activate")
    assert world.assigned(source)["without_first_copy"] == [str(conn)] and world.assigned(source)["follow"]
    assert world.http.post(f"/capture/connections/{conn}/reload", json={"stream_ids": [str(stream)]}).status_code == 409
    assert world.http.post(f"/connections/{conn}/retry-initial-load").status_code == 409


@pytest.mark.parametrize("source, destination, mode, status", [
    ("mysql", {"kind": "postgres", "snapshot_mode": "inline"}, "once", 422),
    ("mysql", {"kind": "postgres", "snapshot_mode": "inline"}, "follow", 200),
    ("salesforce", {}, "changes", 422),
    ("salesforce", {}, "once", 200),
    ("kafka", {}, "once", 422),
])
def test_a_way_that_would_not_be_carried_out_is_refused(world, source, destination, mode, status):
    conn, _ = world.connection(world.source(source), world.destination(**destination))
    assert put(world, conn, mode).status_code == status
    assert put(world, conn, "follow", repeat_minutes=60).status_code == 422


def test_connections_of_older_versions_copy_once(world):
    source = world.source()
    conn, _ = world.connection(source, world.destination(), status="paused")
    world.db.execute(text("UPDATE connections SET sync_type = 'MANUAL'"))
    world.db.commit()
    assert world.http.get(f"/capture/connections/{conn}/mode").json()["copy_mode"] == "once"
    assert world.http.post(f"/connections/{conn}/resume").status_code == 200
    told = world.assigned(source)
    assert told["follow"] is False and len(told["table_reloads"]) == 1


def test_the_slot_goes_when_nobody_follows_the_source(world):
    source = world.source("postgres")
    conn, _ = world.connection(source, world.destination())
    with world.maker() as db:
        assert capture_slots.is_wanted(db, db.get(Source, source))
    put(world, conn, "once")
    assert {s for (s,) in world.all("SELECT status FROM capture_slots WHERE source_id = :s", s=source)} == {"dropping"}
    with world.maker() as db:
        assert not capture_slots.is_wanted(db, db.get(Source, source))


def test_such_copies_are_not_compared_with_their_source(world):
    for mode, word in (("once", "copied once"), ("changes", "only changes")):
        conn, _ = world.connection(world.source(), world.destination())
        put(world, conn, mode)
        with world.maker() as db, pytest.raises(privacy_proof.CannotProve, match=word):
            privacy_proof._follows(db, db.get(Connection, conn))
