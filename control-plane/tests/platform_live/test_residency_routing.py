"""Queries go to the engine in the region of their tables: from the places on the screen to the real policy service."""
import pytest

from app.services.platform import policyd, residency_places
from .test_residency_gate import COLUMNS, FRANKFURT, offline  # noqa: F401  (a fixture)

INDIA = {**FRANKFURT, "aws_region": "ap-south-1", "namespace": "ind"}


@pytest.fixture
def lakes(world):
    world.module("residency")
    source = world.system("source", "postgresql", {}, {**COLUMNS, ("public", "sums"): ["id"]})
    eu, india = world.system("destination", "iceberg", dict(FRANKFURT)), world.system("destination", "iceberg", dict(INDIA))
    for place, table, schema in ((eu, "people", "lake"), (india, "people", "ind"), (india, "sums", "ind")):
        out = world.api.post("/connections", json={
            "connection_name": f"{schema} {table}", "source_id": str(source.source_id), "destination_id": str(place.destination_id), "sync_mode": "cdc",
            "sync_type": "CDC", "status": "draft", "streams": [{**world.stream(table), "destination_schema_name": schema}]})
        assert out.status_code == 201, out.text
    for spot in residency_places.spots(world.db, None):
        residency_places.look(world.db, None, spot)
    world.db.commit()
    engines = [{"engine": "trino", "region": "eu-central-1"}, {"engine": "trino-in", "region": "ap-south-1"}]
    assert world.api.put("/residency/engines", json=engines).json()[1]["serves"] == []
    return world


def route(*tables):
    return policyd.post("/v1/queryflux/route", {"engines": ["trino", "trino-in"], "tables": list(tables)}, 5)


def read(engine, table, *columns):
    schema, name = table.split(".")
    user = {"groups": ["user:admin"]}
    out = policyd.post("/v1/data/queryflux/access", {"input": {
        "identity": user, "action": {"operation": "table.select", "resources": [{"schema": schema, "table": name, "columns": list(columns)}]},
        "context": {"engine": "trino", "clusterGroup": engine}}}, 5)
    return out["result"]["resources"][0]


def test_from_the_places_to_the_engine(lakes):
    assert lakes.api.get("/residency/routing").json() == {"mode": "off", "shared_tables": [], "tables": 0, "without_engine": []}
    assert route("ind.people")["engine"] == "" and read("trino", "ind.people", "id")["allow"]
    lakes.tag("ind.sums", id="none")
    assert lakes.api.put("/residency/routing", json={"mode": "enforce", "shared_tables": ["Ind.Sums"]}).status_code == 204
    lakes.settle()
    assert [route(*t)["engine"] for t in (["lake.people"], ["ind.people"], ["lake.people", "ind.sums"])] == ["trino", "trino-in", "trino"]
    assert "each region on its own" in route("lake.people", "ind.people")["reason"]
    refused = read("trino", "ind.people", "id")
    assert not refused["allow"] and "ap-south-1" in refused["reason"]
    assert read("trino-in", "ind.people", "id")["allow"] and read("trino", "ind.sums", "id")["allow"]
    assert lakes.api.get("/residency/routing").json() == {"mode": "enforce", "shared_tables": ["ind.sums"], "tables": 3, "without_engine": []}

    assert lakes.api.put("/residency/engines", json=[{"engine": "trino", "region": "eu-west-1", "serves": ["eu-*"]}]).status_code == 200
    lakes.settle()
    assert route("lake.people")["engine"] == "trino"
    left = lakes.api.get("/residency/routing").json()["without_engine"]
    assert [t["table_ref"] for t in left] == ["ind.people"] and "no engine in ap-south-1" in left[0]["reason"]


def test_one_name_in_two_regions_belongs_to_no_engine(lakes):
    source = lakes.system("source", "postgresql", {}, COLUMNS)
    other = lakes.system("destination", "iceberg", {**INDIA, "namespace": "lake"})
    assert lakes.connect(source, other, "people").status_code == 201
    for spot in residency_places.spots(lakes.db, None):
        residency_places.look(lakes.db, None, spot)
    lakes.db.commit()
    lakes.api.put("/residency/routing", json={"mode": "watch", "shared_tables": []})
    lakes.settle()
    assert "stored in eu-central-1" in route("lake.people")["reason"] and "ap-south-1" in route("lake.people")["reason"]
    assert read("trino", "lake.people", "id")["allow"]  # only watched
