"""Data must not reach a region that a rule forbids: at creation, start, change, and while running."""
import time

import pytest

from app.models.connection import Connection
from app.models.governance import DataPlace
from app.models.platform import Finding
from app.models.system import Alert
from app.services.platform import policyd, residency_gate, residency_places, residency_regions

FRANKFURT = {"catalog_type": "rest", "catalog_uri": "http://catalog", "warehouse": "s3://lake", "aws_region": "eu-central-1", "namespace": "lake"}
VIRGINIA = {**FRANKFURT, "aws_region": "us-east-1"}
COLUMNS = {("public", "people"): ["id", "mail"], ("public", "prices"): ["id", "amount"]}
EEA = {"allowed_regions": ["area:eea"]}


@pytest.fixture(autouse=True)
def offline(monkeypatch):
    monkeypatch.setattr(residency_regions, "_bucket", lambda name: None)
    monkeypatch.setattr(residency_regions, "_alias", lambda host: None)


@pytest.fixture
def pair(world):
    world.module("residency")
    source = world.system("source", "postgresql", {}, COLUMNS)
    return source, world.system("destination", "iceberg", dict(FRANKFURT)), world.system("destination", "iceberg", dict(VIRGINIA))


def known(world, table="lake.people"):
    world.tag(table, id="none", mail="personal")


def test_forbidden_region_is_refused_and_nothing_is_saved(world, pair):
    source, frankfurt, virginia = pair
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "people").status_code == 201
    refused = world.connect(source, virginia, "people")
    assert refused.status_code == 409 and "us-east-1" in refused.json()["detail"]
    world.db.rollback()
    assert world.db.query(Connection).filter(Connection.destination_id == virginia.destination_id).count() == 0


def test_what_is_known_from_the_lake_counts_for_every_copy(world, pair):
    source, frankfurt, virginia = pair
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "people", "prices").status_code == 201
    world.tag("lake.prices", id="none", amount="none")
    known(world)
    assert world.connect(source, virginia, "prices").status_code == 201
    text = world.connect(source, virginia, "people").json()["detail"]
    assert "mail limited (personal)" in text and "id" not in text.split("limited")[0].split(": ")[-1]


def test_a_table_of_the_same_name_elsewhere_proves_nothing(world, pair):
    source, frankfurt, virginia = pair
    other = world.system("source", "postgresql", {}, {("public", "people"): ["id", "mail"]})
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "people").status_code == 201
    world.tag("lake.people", id="none", mail="none")
    assert world.connect(source, virginia, "people").status_code == 201
    assert "never checked" in world.connect(other, virginia, "people").json()["detail"]


def test_an_emptied_column_may_leave(world, pair):
    source, frankfurt, virginia = pair
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "people").status_code == 201
    known(world)

    def copy(*steps):
        return world.api.post("/connections", json={
            "connection_name": f"x{len(steps)}{steps[0].get('strategy')}", "source_id": str(source.source_id), "sync_mode": "cdc", "sync_type": "CDC",
            "destination_id": str(virginia.destination_id), "streams": [world.stream("people", transform_steps={"transforms": list(steps)})]}).status_code

    null = {"type": "mask", "column": "mail", "strategy": "null"}
    assert copy({"type": "mask", "column": "mail", "strategy": "hash"}) == 409
    assert copy({**null, "output_column": "mail_2"}) == 409
    assert copy({"type": "expression", "expression": "upper(mail)", "output_column": "m"}, null) == 409
    assert copy(null) == 201


def test_unknown_region_and_a_typed_one(world, pair):
    source, _, _ = pair
    minio = world.system("destination", "iceberg", {**VIRGINIA, "s3_endpoint": "http://minio:9000"})
    world.policy("residency", EEA)
    assert "is not known" in world.connect(source, minio, "people").json()["detail"]
    place = f"destination:{minio.destination_id}"
    assert world.api.put("/residency/places", json={"place": place, "region": "de"}).status_code == 200
    assert world.connect(source, minio, "people").status_code == 201
    assert world.api.put("/residency/places", json={"place": "destination:other", "region": "de"}).status_code == 404


def test_a_typed_region_does_not_hide_the_real_one(world, pair):
    source, _, virginia = pair
    world.policy("residency", EEA)
    place = f"destination:{virginia.destination_id}"
    world.api.put("/residency/places", json={"place": place, "region": "eu-central-1"})
    listed = {p["place"]: p for p in world.api.post("/residency/places/find").json()}
    assert listed[place]["found_region"] == "us-east-1" and listed[place]["differs"]
    assert world.connect(source, virginia, "people").status_code == 409


def test_watching_lets_it_through_and_raises_the_alarm(world, pair):
    source, _, virginia = pair
    world.policy("residency", EEA, mode="watch")
    made = world.connect(source, virginia, "people")
    assert made.status_code == 201
    world.db.rollback()
    assert world.db.query(Finding).filter(Finding.kind == "copy_outside_region", Finding.status == "open").count() == 1
    assert world.db.query(Alert).filter(Alert.alert_type == "residency_breach", Alert.severity == "warning").count() == 1
    assert world.api.get(f"/residency/connections/{made.json()['connection_id']}").json()[0]["refused"] is False


def test_adding_a_table_and_resuming(world, pair):
    source, frankfurt, virginia = pair
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "prices", "people").status_code == 201
    world.tag("lake.prices", id="none", amount="none")
    known(world)
    made = world.connect(source, virginia, "prices").json()["connection_id"]
    assert world.api.post(f"/connections/{made}/streams", json=world.stream("people")).status_code == 409
    off = world.api.post(f"/connections/{made}/streams", json=world.stream("people", is_enabled=False))
    assert off.status_code == 201
    assert world.api.patch(f"/connections/{made}/streams/{off.json()['stream_id']}", json={"is_enabled": True}).status_code == 409
    world.db.execute(Connection.__table__.update().where(Connection.connection_id == made).values(status="paused"))
    world.db.commit()
    world.tag("lake.prices", amount="personal")
    for action in ("resume", "activate"):
        assert world.api.post(f"/connections/{made}/{action}", json={}).status_code == 409, action


def test_running_connections_are_found_and_stopped(world, pair):
    source, _, virginia = pair
    made = world.connect(source, virginia, "people").json()["connection_id"]

    def set_active():
        world.db.execute(Connection.__table__.update().where(Connection.connection_id == made).values(status="active"))
        world.db.commit()

    set_active()
    rule = world.policy("residency", EEA)
    assert residency_gate.sweep(world.db, None) == {"checked": 1, "wrong": 1, "paused": 0}
    residency_gate.sweep(world.db, None)
    alerts = world.db.query(Alert).filter(Alert.alert_type == "residency_breach").all()
    assert len(alerts) == 1 and alerts[0].severity == "critical" and "still runs" in alerts[0].message

    world.api.put(f"/platform/policies/{rule['policy_id']}", json={
        "module": "residency", "name": "r", "mode": "enforce", "rule": {**EEA, "pause_running": True}})
    world.settle()
    assert residency_gate.sweep(world.db, None)["paused"] == 1
    row = world.db.get(Connection, made)
    assert row.status == "paused" and "us-east-1" in row.pause_reason

    world.db.query(DataPlace).delete()
    world.tag("lake.people", id="none", mail="none")
    set_active()
    assert residency_gate.sweep(world.db, None) == {"checked": 1, "wrong": 0, "paused": 0}
    world.db.expire_all()
    assert world.db.query(Alert).filter(Alert.alert_type == "residency_breach", Alert.resolved.is_(False)).count() == 0
    assert world.db.query(Finding).filter(Finding.status == "open").count() == 0


def test_the_embedding_server_is_a_place_too(world, pair):
    source, frankfurt, _ = pair
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "people", "prices").status_code == 201
    known(world)
    world.tag("lake.prices", id="none", amount="none")
    store = world.system("destination", "pgvector", {"connect": {
        "host": "db.eu-central-1.rds.amazonaws.com", "embed_url": "https://api.example.com/v1", "text_columns": "people: mail\nprices: amount"}})
    refused = world.connect(source, store, "people").json()["detail"]
    assert "the embedding server api.example.com is not known" in refused and "the destination" not in refused
    assert world.connect(source, store, "prices").status_code == 201
    world.api.put("/residency/places", json={"place": "host:api.example.com", "region": "us-east-1"})
    assert "api.example.com is in us-east-1" in world.connect(source, store, "people").json()["detail"]
    world.api.put("/residency/places", json={"place": "host:api.example.com", "region": "swedencentral"})
    assert world.connect(source, store, "people").status_code == 201


def test_a_second_embedding_server_while_the_model_changes(world, pair):
    source, frankfurt, _ = pair
    world.policy("residency", EEA)
    assert world.connect(source, frankfurt, "people").status_code == 201
    known(world)
    connect = {"host": "db.eu-central-1.rds.amazonaws.com", "embed_url": "https://a.example.com/v1",
               "next_embed_url": "https://b.example.com/v1", "text_columns": "people: mail"}
    quiet = world.system("destination", "pgvector", {"connect": {**connect, "change_model": False}})
    world.api.put("/residency/places", json={"place": "host:a.example.com", "region": "de"})
    assert world.connect(source, quiet, "people").status_code == 201
    changing = world.system("destination", "pgvector", {"connect": {**connect, "change_model": True}})
    refused = world.connect(source, changing, "people")
    assert refused.status_code == 409 and "b.example.com is not known" in refused.json()["detail"]


def test_moving_a_destination(world, pair):
    source, frankfurt, _ = pair
    made = world.connect(source, frankfurt, "people").json()["connection_id"]
    world.db.execute(Connection.__table__.update().where(Connection.connection_id == made).values(status="active"))
    world.db.commit()
    world.policy("residency", EEA)
    change = {"config": {"aws_region": "us-east-1"}}
    assert world.api.patch(f"/destinations/{frankfurt.destination_id}", json=change).status_code == 409
    assert world.api.patch(f"/destinations/{frankfurt.destination_id}", json={"destination_name": "renamed"}).status_code == 200


def test_without_the_policy_service_an_enforced_rule_refuses(world, pair, monkeypatch):
    source, frankfurt, _ = pair
    rule = world.policy("residency", EEA)
    monkeypatch.setattr(policyd.settings, "POLICYD_URL", "http://127.0.0.1:1")
    assert world.connect(source, frankfurt, "people").status_code == 503
    world.api.put(f"/platform/policies/{rule['policy_id']}", json={"module": "residency", "name": "r", "mode": "watch", "rule": EEA})
    assert world.connect(source, frankfurt, "people").status_code == 201


def test_rules_for_some_people_do_not_limit_copies(world, pair):
    source, _, virginia = pair
    world.policy("residency", EEA, subjects=["role:support"])
    world.policy("residency", EEA, engines=["trino"])
    world.policy("residency", EEA, tables=["other.*"])
    assert world.connect(source, virginia, "people").status_code == 201
    world.policy("residency", EEA, tables=["public.people"])  # the name at the source counts too
    assert world.connect(source, virginia, "people").status_code == 409


def test_a_name_server_that_never_answers(world, pair, monkeypatch):
    world.api.post("/residency/places/find")
    before = {p["place"]: p["found_region"] for p in world.api.get("/residency/places").json()}
    monkeypatch.setattr(residency_places, "LOOK_SECONDS", 0.2)
    monkeypatch.setattr(residency_regions, "find", lambda kind, cfg, online=True: time.sleep(3) if online else None)
    started = time.monotonic()
    out = world.api.post("/residency/places/find")
    assert out.status_code == 200 and time.monotonic() - started < 2.5
    assert {p["place"]: p["found_region"] for p in out.json()} == before  # not knowing now does not undo what was known
