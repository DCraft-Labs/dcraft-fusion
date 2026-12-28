"""Rule packs and the register of transfers."""
import csv
import io

import pytest

from app.services.platform import residency_packs, residency_regions

LAKE = {"catalog_type": "rest", "catalog_uri": "http://catalog", "warehouse": "s3://lake", "namespace": "lake"}


@pytest.fixture(autouse=True)
def offline(monkeypatch):
    monkeypatch.setattr(residency_regions, "_bucket", lambda name: None)
    monkeypatch.setattr(residency_regions, "_alias", lambda host: None)


@pytest.fixture
def connected(world):
    """A source in Germany that is copied to Virginia and to Ireland."""
    world.module("residency")
    source = world.system("source", "postgresql", {}, {("public", "people"): ["id", "mail"]}, name="shop")
    world.places = {}
    for region in ("us-east-1", "eu-west-1"):
        dest = world.system("destination", "iceberg", {**LAKE, "aws_region": region}, name=region)
        out = world.connect(source, dest, "people")
        assert out.status_code == 201, out.text
        world.places[region] = (out.json()["connection_id"], f"destination:{dest.destination_id}")
    world.api.post("/residency/places/find")
    assert world.api.put("/residency/places", json={"place": f"source:{source.source_id}", "region": "de"}).status_code == 200
    world.tag("lake.people", mail="personal", id="none")
    return world


def transfers(world):
    out = world.api.get("/residency/transfers")
    assert out.status_code == 200, out.text
    return {r["to_regions"][0]: r for r in out.json()}


def test_every_pack_can_be_created_and_only_watches(world):
    world.module("residency")
    world.module("access")
    listed = world.api.get("/residency/packs").json()
    assert "not legal advice" in listed["note"] and {p["id"] for p in listed["packs"]} == {"gdpr", "dpdp", "pipl", "us"}
    for pack in listed["packs"]:
        keys = [r["key"] for r in pack["rules"]]
        assert all(r["law"] and r["why"] and r["check"] and r["policy_id"] is None for r in pack["rules"])
        out = world.api.post(f"/residency/packs/{pack['id']}", json={"rules": keys})
        assert out.status_code == 201 and len(out.json()["created"]) == len(keys), out.text
        assert world.api.post(f"/residency/packs/{pack['id']}", json={"rules": keys}).json()["created"] == []
    rules = world.api.get("/platform/policies").json()
    assert len(rules) == sum(len(p["rules"]) for p in residency_packs.PACKS) and {r["mode"] for r in rules} == {"watch"}
    world.settle()
    assert world.api.post("/residency/packs/gdpr", json={"rules": ["pipl-transfer"]}).status_code == 404
    assert world.api.post("/residency/packs/none", json={"rules": ["x"]}).status_code == 404


def test_a_pack_rule_judges_copies(connected):
    connected.api.post("/residency/packs/gdpr", json={"rules": ["gdpr-transfer"]})
    connected.settle()
    rows = transfers(connected)
    assert (rows["us-east-1"]["allowed"], rows["us-east-1"]["enforced"]) == (False, False) and "us-east-1" in rows["us-east-1"]["reason"]
    assert rows["eu-west-1"]["allowed"]


def test_what_goes_where(connected):
    rows = transfers(connected)
    row = rows["us-east-1"]
    assert (row["from_countries"], row["to_countries"], row["crosses_border"]) == (["de"], ["us"], True)
    assert (row["tables"], row["personal_columns"], row["unchecked"]) == (["lake.people"], ["people.mail"], 0)
    source = next(p for p in connected.api.get("/residency/places").json() if p["place"].startswith("source:"))
    connected.api.put("/residency/places", json={"place": source["place"], "region": None})
    assert transfers(connected)["us-east-1"]["crosses_border"] is None  # nobody knows where it comes from
    connected.api.put("/residency/places", json={"place": source["place"], "region": "us-west-2"})
    rows = transfers(connected)
    assert rows["us-east-1"]["crosses_border"] is False and rows["eu-west-1"]["crosses_border"] is True


def test_the_map_knows_where_a_destination_is(connected):
    connected.policy("residency", {"allowed_regions": ["area:eea"]})
    row = next(r for r in connected.api.get("/residency/map").json() if r["table_ref"] == "lake.people")
    assert row["region"] is None and row["regions"] in (["us-east-1"], ["eu-west-1"])
    assert row["stored"]["allowed"] is (row["regions"] == ["eu-west-1"])


def test_notes_and_export(connected):
    connection, place = connected.places["us-east-1"]
    note = {"connection_id": connection, "place": place, "purpose": "=reports", "safeguard": "Standard contractual clauses"}
    assert connected.api.put("/residency/transfers", json=note).status_code == 204
    assert connected.api.put("/residency/transfers", json={**note, "place": "destination:other"}).status_code == 404
    row = transfers(connected)["us-east-1"]
    assert row["purpose"] == "=reports" and row["safeguard"].startswith("Standard") and row["updated_by"].startswith("user:")
    out = connected.api.get("/residency/transfers/export")
    lines = {r["to_region"]: r for r in csv.DictReader(io.StringIO(out.text))}
    assert lines["us-east-1"]["purpose"] == "'=reports" and lines["us-east-1"]["crosses_border"] == "yes" and lines["eu-west-1"]["allowed"] == "yes"
    assert connected.api.put("/residency/transfers", json={"connection_id": connection, "place": place}).status_code == 204
    assert transfers(connected)["us-east-1"]["purpose"] is None


def test_regions_that_cannot_be_read_are_refused(world):
    for wrong in ("country:germany", "area:europe", "not:", "not:country:", "country:eu", "a b"):
        out = world.api.post("/platform/policies", json={"module": "residency", "name": "x", "rule": {"allowed_regions": [wrong]}})
        assert out.status_code == 422, wrong
    out = world.api.post("/platform/policies", json={"module": "residency", "name": "x", "rule": {"allowed_regions": [" EU-West-1 ", "NOT:country:RU"]}})
    assert out.json()["rule"]["allowed_regions"] == ["eu-west-1", "not:country:ru"]
