"""Where encryption keys may be: the rule on the screen, the real policy service, and connections that are refused."""
from types import SimpleNamespace as Row

import pytest

from app.models.system import Alert
from app.services.platform import policyd, residency_gate, residency_keys, residency_regions
from .test_residency_gate import COLUMNS, FRANKFURT, offline  # noqa: F401  (a fixture)

ARN = "arn:aws:kms:{}:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
EEA = {"mode": "enforce", "regions": ["area:eea"], "installation_region": "eu-central-1"}


@pytest.fixture(autouse=True)
def fresh(monkeypatch):
    monkeypatch.setattr(residency_keys, "_seen", {})
    monkeypatch.setattr(residency_keys, "customer_keys", None)


@pytest.fixture
def pair(world):
    world.module("residency")
    return world.system("source", "postgresql", {}, COLUMNS), lambda **more: world.system("destination", "iceberg", {**FRANKFURT, **more})


def alerts(world):
    world.db.expire_all()
    return [(a.severity, a.resolved) for a in world.db.query(Alert).filter(Alert.alert_type == "key_outside_region").order_by(Alert.triggered_at)]


def test_the_key_of_the_installation(world, pair):
    source, lake = pair
    assert world.api.get("/residency/keys").json()["mode"] == "off"
    assert world.connect(source, lake(), "people").status_code == 201
    out = world.api.put("/residency/keys", json={**EEA, "installation_region": None}).json()
    assert out["keys"] == [{"name": "the key of this installation", "kind": "installation", "region": None, "proven": False, "in_use": True,
                            "problem": "Nobody knows in which region the key of this installation is. Type it under Residency, Encryption keys"}]
    refused = world.connect(source, lake(), "people")
    assert refused.status_code == 409 and "Nobody knows in which region" in refused.json()["detail"]
    assert alerts(world) == [("critical", False)]
    world.api.put("/residency/keys", json={**EEA, "installation_region": "ap-south-1"})
    assert "is in ap-south-1. Allowed: area:eea" in world.connect(source, lake(), "people").json()["detail"]
    world.api.put("/residency/keys", json={**EEA, "mode": "watch", "installation_region": "ap-south-1"})
    assert world.connect(source, lake(), "people").status_code == 201 and alerts(world) == [("warning", False)]
    world.api.put("/residency/keys", json=EEA)
    assert world.connect(source, lake(), "people").status_code == 201 and alerts(world) == [("warning", True)]


def test_the_key_of_the_files_in_a_lake(world, pair):
    source, lake = pair
    world.api.put("/residency/keys", json=EEA)
    inside, outside = lake(sse_type="sse-kms", sse_kms_key_id=ARN.format("eu-central-1")), lake(sse_type="sse-kms", sse_kms_key_id=ARN.format("us-east-1"))
    alias, unused = lake(sse_type="dsse-kms", sse_kms_key_id="alias/lake"), lake(sse_type="none", sse_kms_key_id=ARN.format("us-east-1"))
    assert [world.connect(source, d, "people").status_code for d in (inside, outside, alias, unused)] == [201, 409, 201, 201]
    keys = {k["name"]: k for k in world.api.get("/residency/keys").json()["keys"]}
    assert len(keys) == 4
    assert keys[f'the KMS key of the destination "{alias.destination_name}"'] | {"proven": False, "region": "eu-central-1"} == keys[f'the KMS key of the destination "{alias.destination_name}"']
    residency_gate.sweep(world.db, None)
    assert alerts(world) == [("critical", False)]


def test_what_cannot_be_checked_is_refused(world, pair, monkeypatch):
    source, lake = pair
    dest = lake()
    world.api.put("/residency/keys", json=EEA)
    residency_keys._seen.clear()

    def away(*_, **__):
        raise policyd.Unavailable("The policy service did not answer")
    monkeypatch.setattr(policyd, "allowed", away)
    assert world.connect(source, dest, "people").status_code == 503


@pytest.mark.parametrize("body", [{"mode": "enforce", "regions": []}, {"mode": "watch", "regions": ["not:country:us"]}, {"mode": "watch", "regions": ["area:moon"]},
                                  {"mode": "watch", "regions": ["area:eea"], "installation_region": "a b"}])
def test_rules_that_cannot_be_read(world, pair, body):
    assert world.api.put("/residency/keys", json=body).status_code == 422


def test_the_rule_for_a_customers_own_key(world, pair, monkeypatch):
    """With places in the shape of wave4/keys-interface.md. The module itself comes with another branch."""
    source, lake = pair
    dest = lake()
    place = lambda region, country=None, provider="aws_kms": Row(provider=provider, region=region, country=country, proven=provider == "aws_kms")  # noqa: E731
    assert residency_keys.check(world.db, None, place("us-east-1")) is None  # no rule
    world.api.put("/residency/keys", json={"mode": "enforce", "regions": ["country:in"], "installation_region": None})
    ask = lambda p: residency_keys.check(world.db, None, p)  # noqa: E731
    assert ask(place("ap-south-1")) is None and ask(place("IN", "IN", "vault")) is None
    assert ask(place("mumbai-cellar", "IN", "vault")) is None  # only the country is known
    assert "This key is in us-east-1. Allowed: country:in" == ask(place("us-east-1", "US"))
    assert "Nobody knows" in ask(place(None, None, "vault")) and "Nobody knows" in ask(None)

    held = [Row(name="ours", provider="aws_kms", region="ap-south-1", country="IN", proven=True, state="working", in_use=True)]
    monkeypatch.setattr(residency_keys, "customer_keys", Row(places=lambda db, bank_id: held))
    assert world.connect(source, dest, "people").status_code == 201  # the key of the installation protects nothing of this customer
    residency_keys._seen.clear()
    monkeypatch.setattr(policyd, "allowed", lambda *_: (_ for _ in ()).throw(policyd.Unavailable("away")))
    assert ask(place("ap-south-1")) is None and "cannot be checked now" in ask(place("ap-south-2")) and ask(None)
    held[0].state = "forbidden"
    assert "cannot be checked now" in ask(place("ap-south-1"))


def test_a_stream_is_in_the_region_of_its_settings():
    find = lambda **cfg: residency_regions.find("kinesis", cfg, online=False)  # noqa: E731
    assert find(region="eu-central-1").region == "eu-central-1"
    assert find(region="eu-central-1", endpoint="https://vpce-1.kinesis.us-east-1.vpce.amazonaws.com").region == "us-east-1"
    assert find(region="eu-central-1", endpoint="http://localstack:4566") is None and find() is None
    assert residency_regions.find("motherduck", {"region": "eu-west-1", "storage": "s3", "bucket": "b"}, online=False).region == "eu-west-1"
