"""One table for one copy, and what a reload removed."""
import pytest

CLICK = {"host": "ch.example.com", "username": "u"}
WAREHOUSES = {
    "clickhouse": (CLICK, {**CLICK, "host": "CH.example.com"}, {**CLICK, "host": "other.example.com"}),
    "snowflake": ({"account": "a-b", "database": "D"}, {"account": "A-B", "database": "d"}, {"account": "a-b", "database": "E"}),
    "bigquery": ({"project": "p"}, {"project": "p", "location": "EU"}, {"project": "q"}),
    "redshift": ({"host": "r.example.com", "database": "d"}, {"host": "R.example.com", "port": 5439, "database": "D", "folder": "x"}, {"host": "r.example.com", "database": "e"}),
    "motherduck": ({"region": "eu-west-1", "database": "d"}, {"region": "eu-west-1", "database": "D", "bucket": "x"}, {"region": "eu-west-1", "database": "e"}),
    "fabric": ({"workspace": "w", "lakehouse": "l"}, {"workspace": "W", "lakehouse": "L", "region": "westeurope"}, {"workspace": "w", "lakehouse": "m"}),
    "delta": ({"storage": "Amazon S3 or compatible", "bucket": "b", "folder": "f"}, {"storage": "Amazon S3 or compatible", "bucket": "b", "folder": "/f/"},
              {"storage": "Amazon S3 or compatible", "bucket": "b", "folder": "g"}),
    "qdrant": ({"url": "http://q:6333"}, {"url": "http://q:6333/"}, {"url": "http://r:6333"}),
    "postgresql": ({"host": "h", "database_name": "d", "snapshot_mode": "transform_worker"}, {"host": "h", "port": 5432, "database_name": "d", "snapshot_mode": "transform_worker"},
                 {"host": "h", "port": 5433, "database_name": "d", "snapshot_mode": "transform_worker"}),
}


@pytest.mark.parametrize("kind", WAREHOUSES)
def test_a_second_table_into_the_same_one_is_refused(world, kind):
    here, same, other = WAREHOUSES[kind]
    first = world.destination(kind, **here)
    assert world.connect(world.source(), first, "orders", "people").status_code == 201
    for dest in (first, world.destination(kind, **same)):
        refused = world.connect(world.source(), dest, "x", "y:Orders")
        assert refused.status_code == 409 and "already fills the table out.orders" in refused.json()["detail"], refused.text
    assert world.connect(world.source(), world.destination(kind, **other), "orders").status_code == 201
    assert world.connect(world.source(), first, "orders", to="elsewhere").status_code == 201


def test_pgvector_and_postgres_can_be_one_database(world):
    pg = world.destination("postgresql", host="h", database_name="d", snapshot_mode="transform_worker")
    vectors = world.destination("pgvector", host="h", database="d")
    assert world.connect(world.source(), pg, "t").status_code == 201
    assert world.connect(world.source(), vectors, "t").status_code == 409


def test_within_one_connection_and_when_a_stream_changes(world):
    dest = world.destination("clickhouse", **CLICK)
    refused = world.connect(world.source(), dest, "a", "b:a")
    assert refused.status_code == 409 and "Another table of this connection" in refused.json()["detail"]
    conn = world.connect(world.source(), dest, "a").json()["connection_id"]
    assert world.api.post(f"/connections/{conn}/streams", json=world.stream("b:A")).status_code == 409
    added = world.api.post(f"/connections/{conn}/streams", json=world.stream("b"))
    assert added.status_code == 201, added.text
    stream = f"/connections/{conn}/streams/{added.json()['stream_id']}"
    assert world.api.patch(stream, json={"destination_table_name": "a"}).status_code == 409
    assert world.api.patch(stream, json={"destination_table_name": "c"}).status_code == 200


def test_a_draft_takes_no_table_and_a_deleted_connection_gives_it_back(world):
    dest = world.destination("clickhouse", **CLICK)
    draft = world.connect(world.source(), dest, "a", status="draft").json()["connection_id"]
    conn = world.connect(world.source(), dest, "a").json()["connection_id"]
    assert world.api.post(f"/connections/{draft}/activate", json={"validate_first": False}).status_code == 409
    assert world.api.patch(f"/connections/{draft}", json={"status": "active"}).status_code == 409
    assert world.api.post(f"/connections/{conn}/pause").status_code == 200
    assert world.connect(world.source(), dest, "a").status_code == 409  # its rows are still there
    assert world.api.delete(f"/connections/{conn}").status_code == 204
    assert world.api.post(f"/connections/{draft}/activate", json={"validate_first": False}).status_code == 200


def test_one_connection_fills_a_lake_table(world):
    lake = world.destination("iceberg", catalog_type="nessie", nessie_uri="http://n")
    assert world.connect(world.source(), lake, "a").status_code == 201
    assert world.connect(world.source(), lake, "a").status_code == 409
    assert world.connect(world.source(), lake, "b").status_code == 201


def test_a_destination_is_not_moved_onto_the_tables_of_another(world):
    from app.models.connection import Stream

    lake = {"catalog_type": "nessie", "nessie_uri": "http://n"}
    first, second, empty = (world.destination("iceberg", **{**lake, "namespace": n}) for n in ("one", "two", "three"))
    assert world.connect(world.source(), first, "a", to=None).status_code == 201
    copy = world.connect(world.source(), second, "a", to=None).json()["connection_id"]

    def change(dest, **config):
        return world.api.patch(f"/destinations/{dest.destination_id}", json={"config": config}).status_code

    assert change(second, namespace="one") == 200 and change(second, namespace="two") == 200, "each table keeps its schema"
    world.db.query(Stream).filter(Stream.connection_id == copy).update({"destination_schema_name": None})  # as older versions stored it
    world.db.commit()
    assert change(second, namespace="one") == 409
    assert world.api.post(f"/connections/{copy}/pause").status_code == 200
    assert change(second, namespace="one") == 409, "the connection could go on afterwards"
    assert change(second, namespace="four") == 200 and change(second, namespace="two") == 200
    assert change(empty, namespace="one") == 200, "nothing writes there yet"
    other = world.destination("iceberg", catalog_type="nessie", nessie_uri="http://m", namespace="one")
    assert world.connect(world.source(), other, "a", to=None).status_code == 201
    assert change(other, nessie_uri="http://n") == 409
    assert change(first, warehouse="w") == 200, "still its own table"

    click, clack = world.destination("clickhouse", **CLICK), world.destination("clickhouse", **{**CLICK, "host": "elsewhere"})
    assert world.connect(world.source(), click, "a").status_code == world.connect(world.source(), clack, "a").status_code == 201
    moved = world.api.patch(f"/connect/destinations/{clack.destination_id}", json={"settings": {**CLICK, "password": "p"}})
    assert moved.status_code == 409, moved.text


def test_what_a_reload_removed(world, worker):
    from app.models.connection import Stream

    dest = world.destination("clickhouse", **CLICK)
    one = world.connect(world.source(), dest, "a", "b").json()["connection_id"]
    tables = worker.get(f"/connect/connections/{one}/tables").json()["tables"]
    assert {(t["source_schema"], t["source_table"], t["dest_schema"], t["dest_table"], t["enabled"], t["shared"], t["clear"]) for t in tables} == {
        ("public", "a", "out", "a", True, False, False), ("public", "b", "out", "b", True, False, False)}
    report = {"tables": [{"table_ref": "out.a", "removed": 7, "kept_because": ""}, {"table_ref": "out.b", "removed": 0, "kept_because": "messages were lost"}]}
    for _ in range(2):  # the writer sends it again after a crash
        assert worker.post(f"/connect/connections/{one}/reloaded", json=report).status_code == 204
    copy = world.api.get(f"/connect/connections/{one}/copy").json()
    assert {(r["table_ref"], r["removed"], r["kept_because"]) for r in copy["reloads"]} == {("out.a", 7, ""), ("out.b", 0, "messages were lost")}
    assert copy["shared"] == [] and copy["needs_move"] is None
    (alert,) = world.api.get("/alerts").json()["alerts"]
    assert alert["alert_type"] == "connect_rows_kept" and "out.b: messages were lost" in alert["message"] and "out.a" not in alert["message"]
    report["tables"][1]["kept_because"] = ""
    worker.post(f"/connect/connections/{one}/reloaded", json=report)
    assert [a for a in world.api.get("/alerts").json()["alerts"] if a["status"] != "resolved"] == []

    # A connection of an older version may already share its table.
    two = world.connect(world.source(), dest, "a:other").json()["connection_id"]
    world.db.query(Stream).filter(Stream.connection_id == two).update({"destination_table_name": "A"})
    world.db.commit()
    assert [t["source_table"] for t in worker.get(f"/connect/connections/{one}/tables").json()["tables"] if t["shared"]] == ["a"]
    assert [s["table_ref"] for s in world.api.get(f"/connect/connections/{two}/copy").json()["shared"]] == ["out.a"]


def test_only_a_worker_may_report(world, app):
    from fastapi.testclient import TestClient

    conn = world.connect(world.source(), world.destination("clickhouse", **CLICK), "a").json()["connection_id"]
    stranger = TestClient(app, base_url="http://test/api/v1")
    assert stranger.get(f"/internal/connect/connections/{conn}/tables").status_code in (401, 403)
    assert stranger.post(f"/internal/connect/connections/{conn}/reloaded", json={"tables": []}).status_code in (401, 403)
    assert stranger.get(f"/connect/connections/{conn}/copy").status_code in (401, 403)
