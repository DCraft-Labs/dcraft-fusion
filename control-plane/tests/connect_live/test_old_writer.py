"""PostgreSQL destinations of older releases, and connections that nobody serves."""
from datetime import datetime, timedelta, timezone

import pytest

from app.services.platform import old_writer

OLD = {"host": "h", "database_name": "d", "schema_name": "sales"}


@pytest.fixture
def old(world, redis_client):
    """An old destination with one active and one paused connection."""
    from app.models.connection import Stream

    dest = world.destination("postgresql", **OLD)
    active, paused = (world.connect(world.source(), dest, t).json()["connection_id"] for t in ("a", "b"))
    assert world.api.post(f"/connections/{paused}/pause").status_code == 200
    world.db.query(Stream).filter(Stream.connection_id == active).update({"destination_schema_name": None})
    world.db.commit()
    return str(dest.destination_id), active, paused


def alerts(world, kind=old_writer.NOT_SERVED):
    world.db.rollback()
    return [a for a in world.api.get("/alerts").json()["alerts"] if a["alert_type"] == kind and a["status"] != "resolved"]


def test_it_is_seen_and_moved(world, worker, old, redis_client, db):
    dest, active, paused = old
    old_writer.watch(db)
    (alert,) = alerts(world)
    assert alert["severity"] == "critical" and "Move to the present writer" in alert["message"] and alert["connection_id"] == active
    assert world.api.get(f"/connect/destinations/{dest}/writer").json()["needs_move"]
    assert world.api.get(f"/connect/connections/{active}/copy").json()["needs_move"] == dest
    moved = world.api.post(f"/connect/destinations/{dest}/move")
    assert moved.status_code == 200, moved.text
    assert len(moved.json()["loading_again"]) == 1
    assert alerts(world) == [] and not world.api.get(f"/connect/destinations/{dest}/writer").json()["needs_move"]
    assert world.api.post(f"/connect/destinations/{dest}/move").status_code == 409
    # Its rows stay where the older writer put them, and the first load removes what is gone at the source.
    (table,) = worker.get(f"/connect/connections/{active}/tables").json()["tables"]
    assert (table["dest_schema"], table["dest_table"], table["clear"]) == ("sales", "a", True)
    assert worker.get(f"/connect/connections/{paused}/tables").json()["tables"][0]["clear"]
    worker.post(f"/connect/connections/{active}/reloaded", json={"tables": [{"table_ref": "sales.a", "removed": 3}]})
    assert not worker.get(f"/connect/connections/{active}/tables").json()["tables"][0]["clear"]
    # A table or a connection that is added later has nothing of the older writer.
    assert world.api.post(f"/connections/{paused}/streams", json=world.stream("c")).status_code == 201
    assert [t["clear"] for t in worker.get(f"/connect/connections/{paused}/tables").json()["tables"] if t["source_table"] == "c"] == [False]

def test_not_while_the_older_writer_runs(world, old, redis_client, db):
    from app.models.connection import Connection

    dest, active, _ = old
    source = db.get(Connection, active).source_id
    key = f"cdc:b:t:{source}:public:a"
    redis_client.xadd(key, {"op": "c"})
    redis_client.xgroup_create(key, old_writer.OLD_GROUP, id="0")
    redis_client.xreadgroup(old_writer.OLD_GROUP, "dev-consumer-1", {key: ">"})
    refused = world.api.post(f"/connect/destinations/{dest}/move")
    assert refused.status_code == 409 and "still runs" in refused.json()["detail"]
    assert world.api.get(f"/connect/destinations/{dest}/writer").json()["needs_move"]
    old_writer.watch(db)
    assert alerts(world) == []


@pytest.mark.parametrize("why, text", [("ssh", "SSH tunnel"), ("load", "CAPTURE_FIRST_LOAD")])
def test_what_cannot_be_moved_stays_as_it_was(world, old, db, monkeypatch, why, text):
    from app.config import Settings
    from app.models.source_destination import Destination

    dest = db.get(Destination, old[0])
    if why == "ssh":
        dest.connection_config = {**dest.connection_config, "ssh_config": {"tunnel_host": "x"}}
        db.commit()
    else:
        monkeypatch.setattr(Settings, "capture_loads_type", lambda *_: False)
    refused = world.api.post(f"/connect/destinations/{old[0]}/move")
    assert refused.status_code == 409 and text in refused.json()["detail"]
    db.expire_all()
    assert "snapshot_mode" not in dest.connection_config


def test_old_streams_go_once_nobody_can_read_them(world, old, redis_client, db):
    from app.models.connection import Connection
    from app.models.source_destination import Destination

    dest, active, _ = old
    key = f"cdc:b:t:{db.get(Connection, active).source_id}:public:a"
    redis_client.xadd(key, {"op": "c"})
    assert world.api.post(f"/connect/destinations/{dest}/move").status_code == 200
    db.expire_all()
    old_writer.watch(db)
    assert redis_client.exists(key)  # the capture worker may not know yet
    row = db.get(Destination, dest)
    row.connection_config = {**row.connection_config, "moved_at": (datetime.now(timezone.utc) - timedelta(minutes=11)).isoformat()}
    db.commit()
    old_writer.watch(db)
    assert not redis_client.exists(key) and "old_streams" not in db.get(Destination, dest).connection_config


def test_a_writer_that_does_not_ask_for_changes(world, redis_client, db, monkeypatch):
    conn = world.connect(world.source(), world.destination("clickhouse", host="h"), "a").json()["connection_id"]
    stream = f"fusion:connect:stream:{conn}"
    first = "1000-0"
    redis_client.xadd(stream, {"task": "{}"}, id=first)
    old_writer.watch(db)
    (alert,) = alerts(world)
    assert "connector service" in alert["message"]
    redis_client.xgroup_create(stream, "g", id="0")
    old_writer.watch(db)
    assert len(alerts(world)) == 1
    redis_client.xreadgroup("g", "me", {stream: ">"})  # read, not yet written: it is at work
    old_writer.watch(db)
    assert alerts(world) == []
    monkeypatch.setattr(old_writer, "SILENT_MS", -1)  # as if it had read it long ago
    old_writer.watch(db)
    assert len(alerts(world)) == 1
    redis_client.xack(stream, "g", first)
    old_writer.watch(db)
    assert alerts(world) == []
