"""Changes that a writer set aside: list them, send them again, throw them away."""
import json

import pytest

SECRET = "Ann Smith"


def put(client, conn, table, reason, keys=("k1",), task=None):
    task = task or {"format": 2, "type": "cdc_transform", "events": [{"pk": {"id": 1}, "row": {"name": SECRET}}]}
    fields = {"task": json.dumps(task), "table": table, "reason": reason, "entry": "1-1"}
    if keys is not None:
        fields["keys"] = json.dumps(list(keys))
    letter = client.xadd(f"fusion:connect:dead:{conn}", fields)
    for key in keys or ():
        client.hset(f"fusion:connect:waiting:{conn}:{table}", key, f"{letter} 1-1")
    return letter


def asked(client, conn, prefix="fusion:connect:stream:"):
    return [(t["type"], t["letter"], t["force"]) for t in (json.loads(f["task"]) for _, f in client.xrange(prefix + conn))]


@pytest.fixture
def conn(world):
    return world.connect(world.source(), world.destination("clickhouse", host="h"), "a", "b").json()["connection_id"]


def test_the_list_names_reasons_but_no_values(world, conn, redis_client):
    one = put(redis_client, conn, "out.a", "too long")
    put(redis_client, conn, "out.a", "too long", keys=None)
    put(redis_client, conn, "out.b", "old", keys=None, task={"table": "b", "row": {"name": SECRET}})
    overview = world.api.get("/dlq").json()
    assert [c["changes"] for c in overview["connections"]] == [3]
    detail = world.api.get(f"/dlq/{conn}")
    assert detail.status_code == 200, detail.text
    d = detail.json()
    assert d["writer"] == "connector service" and d["can_list"] and d["changes_total"] == 3
    assert {(g["table_ref"], g["reason"], g["count"], g["needs_force"], g["not_usable"]) for g in d["changes"]} == {
        ("out.a", "too long", 2, 1, 0), ("out.b", "old", 1, 0, 1)}
    listed = world.api.get(f"/dlq/{conn}/changes", params={"table_ref": "out.a"})
    assert [(x["id"], x["rows"], x["needs_force"], x["usable"]) for x in listed.json()][0] == (one, 1, False, True)
    assert len(world.api.get(f"/dlq/{conn}/changes", params={"after": one}).json()) == 2
    assert SECRET not in detail.text + listed.text


def test_send_again(world, conn, redis_client):
    one, two = put(redis_client, conn, "out.a", "r"), put(redis_client, conn, "out.a", "r", keys=None)
    old = put(redis_client, conn, "out.b", "old", keys=None, task={"table": "b"})
    replay = f"/dlq/{conn}/changes/replay"
    assert world.api.post(replay, json={"id": one}).json() == {"queued": 1, "needs_force": 0}
    assert world.api.post(replay, json={"all": True}).json() == {"queued": 1, "needs_force": 1}
    assert world.api.post(replay, json={"id": two, "force": True}).json()["queued"] == 1
    refused = world.api.post(replay, json={"id": old, "force": True})
    assert refused.status_code == 409 and "Load the table again" in refused.json()["detail"]
    assert asked(redis_client, conn) == [("replay", one, False), ("replay", one, False), ("replay", two, True)]
    assert redis_client.smembers("fusion:connect:active_connections") == {conn}
    for wrong in ({}, {"id": one, "all": True}, {"id": "x"}, {"table_ref": "a", "id": one}):
        assert world.api.post(replay, json=wrong).status_code == 422


def test_postgres_letters_go_to_their_own_writer(world, redis_client):
    dest = world.destination("postgresql", host="h", database_name="d", snapshot_mode="transform_worker")
    conn = world.connect(world.source(), dest, "a").json()["connection_id"]
    one = put(redis_client, conn, "out.a", "r")
    assert world.api.post(f"/dlq/{conn}/changes/replay", json={"all": True}).json()["queued"] == 1
    assert asked(redis_client, conn, "fusion:transforms:stream:") == [("replay", one, False)]


def test_throw_away_needs_a_reason_and_forgets_only_its_own_keys(world, conn, redis_client, db):
    from app.models.platform import Evidence

    one, two = put(redis_client, conn, "out.a", "r", keys=("k1", "k2")), put(redis_client, conn, "out.a", "s", keys=("k2",))
    discard = f"/dlq/{conn}/changes/discard"
    assert world.api.post(discard, json={"id": one}).status_code == 422
    done = world.api.post(discard, json={"id": one, "why": "a test order"})
    assert done.json() == {"discarded": 1, "left": 1}
    assert redis_client.hgetall(f"fusion:connect:waiting:{conn}:out.a") == {"k2": f"{two} 1-1"}
    bodies = [json.loads(e.body) for e in db.query(Evidence).filter(Evidence.subject == conn).order_by(Evidence.seq)]
    assert [b.get("why") for b in bodies if b["id"] == one] == ["a test order", None]  # before the work, and what came of it


def test_the_lake_has_no_single_messages(world, redis_client):
    lake = world.destination("iceberg", catalog_type="nessie", nessie_uri="http://n")
    conn = world.connect(world.source(), lake, "a").json()["connection_id"]
    detail = world.api.get(f"/dlq/{conn}").json()
    assert detail["writer"] == "lake writer" and not detail["can_list"]
    assert world.api.get(f"/dlq/{conn}/changes").status_code == 422
    assert world.api.post(f"/dlq/{conn}/changes/replay", json={"id": "1-1"}).status_code == 422


def test_the_alert_rule_counts_both(world, conn, redis_client, db):
    from app.models.connection import Connection
    from app.services.alerts import measure

    put(redis_client, conn, "out.a", "r")
    redis_client.xadd(f"fusion:sink:dead:{conn}", {"task": "{}"})
    assert measure._set_aside(db, db.get(Connection, conn)) == 2
