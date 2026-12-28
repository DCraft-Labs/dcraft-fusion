"""The rule on key regions with the real module for customers' own keys. Runs only where both are."""
import json

import pytest

from app.models.platform import KeyReference
from app.services.platform import residency_keys

store = pytest.importorskip("app.services.keys.store")
fake = pytest.importorskip("tests.test_platform.fake_keys")

from app.services.keys import places, rounds  # noqa: E402
from app.services.keys.models import CustomerDataKey  # noqa: E402
from app.utils import addresses, crypto  # noqa: E402
from .test_residency_gate import COLUMNS, FRANKFURT, offline  # noqa: E402,F401  (a fixture)


@pytest.fixture
def no_keys(world):
    def clean():
        world.db.rollback()
        for model in (CustomerDataKey, KeyReference):
            world.db.query(model).delete()
        world.db.commit()
        store.forget()
    clean()
    yield
    clean()


def test_a_customers_own_key_outside(world, no_keys, monkeypatch):
    assert residency_keys.check in store.CHECKS
    monkeypatch.setattr(addresses, "aws_client", fake.Aws())
    monkeypatch.setattr(store, "LOOK", 0.0)
    world.module("residency")
    db = world.db
    ref = KeyReference(purpose=store.PURPOSE, provider="aws_kms", address=fake.ARN, name="ours", active=True, state="working",
                       login_encrypted=crypto.encrypt_secret(json.dumps(fake.AWS_LOGIN)))
    ref.region = store.service_of(ref).place().region
    db.add(ref)
    db.flush()
    store.new_key(db, None, ref)
    db.commit()
    source, lake = world.system("source", "postgresql", {}, COLUMNS), world.system("destination", "iceberg", dict(FRANKFURT))
    rule = lambda *regions: world.api.put("/residency/keys", json={"mode": "enforce", "regions": list(regions)}).json()["keys"][0]  # noqa: E731
    key = rule("country:in")
    assert (key["region"], key["proven"], key["in_use"], key["problem"]) == ("ap-south-1", True, True, None)
    assert rounds.check(db, ref) == "working" and world.connect(source, lake, "people").status_code == 201
    assert "Nobody knows" in rounds.broken_rule(db, None, None), "back to the key of the installation"
    db.commit()

    assert "is in ap-south-1. Allowed: area:eea" in rule("area:eea")["problem"]
    refused = world.connect(source, lake, "people")
    assert refused.status_code == 409 and "ap-south-1" in refused.json()["detail"]
    assert rounds.check(db, ref) == "forbidden" and places(db, None)[0].state == "forbidden"
    db.commit()
    world.api.put("/residency/keys", json={"mode": "off"})
    assert rounds.check(db, ref) == "working"
    db.commit()
