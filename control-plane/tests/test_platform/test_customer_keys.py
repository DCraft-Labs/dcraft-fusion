"""The customer's own key: four key services (fakes with real cryptography), the states, and that stored secrets follow it."""
import json
import pathlib
import uuid
from datetime import timedelta

import pytest
import requests
from sqlalchemy import text

from app.config import settings
from app.models.platform import KeyReference
from app.models.system import Alert
from app.services.keys import KeyUnavailable, people, places, providers, rewrap, rounds, sealed, store
from app.services.keys.models import CustomerDataKey, PersonKey
from app.utils import addresses, crypto
from tests.test_platform import fake_keys as fake

CANARY = "canary-password-7431"


@pytest.fixture(autouse=True)
def fresh(db, monkeypatch):
    """Nothing opened before, and the session of the test instead of one of the application."""
    class Same:
        def __enter__(self):
            return db

        def __exit__(self, *_):
            pass
    monkeypatch.setattr("app.database.SessionLocal", Same)
    monkeypatch.setattr(store, "LOOK", 0.0)
    monkeypatch.setattr(store, "REST", 0.0)
    store.forget()
    yield
    store.forget()


@pytest.fixture
def aws(monkeypatch):
    service = fake.Aws()
    monkeypatch.setattr(addresses, "aws_client", service)
    return service


BODY = {"name": "Our key", "provider": "aws_kms", "address": fake.ARN, "login": fake.AWS_LOGIN, "confirm": "I hold this key"}


def later(db, **by):
    db.query(KeyReference).update({"checked_at": rounds._now() - timedelta(**by)})
    db.commit()


def test_python_and_go_write_the_same():
    import base64
    for given in json.loads((pathlib.Path(__file__).parents[3] / "platform-go/internal/keys/testdata/sealed.json").read_text()):
        key, text_ = base64.b64decode(given["key"]), given["text"]
        assert sealed.key_id(given["sealed"]) == given["id"] and sealed.open_value(key, given["sealed"]) == text_
        assert sealed.value_hash(key, text_) == given["hash"]
        assert sealed.Fixed(key).token(text_) == given["token"] and sealed.Fixed(key).open(given["token"]) == text_
        assert sealed.open_value(key, sealed.seal(given["id"], key, text_)) == text_
        for bad in (given["sealed"][:-4] + "AAAA", "dk1.x", "plain"):
            with pytest.raises(ValueError):
                sealed.open_value(key, bad)
        with pytest.raises(ValueError):
            sealed.Fixed(key).open(given["token"][:-4] + "AAAA")


@pytest.mark.parametrize("kind", ["aws_kms", "azure_kv", "gcp_kms", "vault"])
def test_each_service_wraps_and_unwraps(kind, monkeypatch, aws):
    web = fake.Web()
    vault = fake.Vault()
    if kind != "vault":
        monkeypatch.setattr(requests.Session, "request", lambda s, m, u, **kw: web.request(s, m, u, **kw))
    monkeypatch.setattr("app.config.settings.ALLOWED_INTERNAL_HOSTS", f"127.0.0.1:{vault.server.server_port}")
    address, region, login, service, country = {
        "aws_kms": (fake.ARN, None, fake.AWS_LOGIN, aws, "IN"),
        "azure_kv": (fake.AZURE, "westeurope", {"tenant_id": "t", "client_id": "c", "client_secret": "right"}, web, "NL"),
        "gcp_kms": (fake.GOOGLE, "us-east1", {"service_account_json": web.file()}, web, "IN"),
        "vault": (vault.address, "DE", {"role_id": "r", "secret_id": "s"}, vault, "DE")}[kind]
    made = providers.provider(kind, address, region, login, "customer 1")
    assert made.place().country == country and made.place().proven is (kind in ("aws_kms", "gcp_kms"))
    raw = b"k" * 32
    wrapped, version = made.wrap(raw)
    assert raw not in wrapped.encode() and made.unwrap(wrapped, version) == raw
    service.rotate()
    if kind == "azure_kv":
        from cryptography.hazmat.primitives.asymmetric import rsa
        web.rsa["1" * 32] = rsa.generate_private_key(65537, 2048)
    assert made.unwrap(wrapped, version) == raw, "what the version before wrapped can still be opened"
    if kind != "aws_kms":  # AWS does not say it
        assert made.wrap(raw)[1] != version
    if kind in ("aws_kms", "gcp_kms"):
        with pytest.raises(providers.Withdrawn):
            providers.provider(kind, address, region, login, "customer 2").unwrap(wrapped, version)
    service.off = True
    with pytest.raises(providers.Withdrawn):
        made.unwrap(wrapped, version)
    if kind != "vault":
        service.off, service.down = False, True
    else:
        vault.server.shutdown()
        vault.server.server_close()
    with pytest.raises(providers.Unreachable):
        made.unwrap(wrapped, version)


@pytest.mark.parametrize("kind,address,region,login", [
    ("aws_kms", "alias/x", None, fake.AWS_LOGIN), ("aws_kms", fake.ARN, None, {}), ("aws_kms", fake.ARN, None, {"access_key_id": "a", "role_arn": "r"}),
    ("azure_kv", "https://evil.example/keys/k", "westeurope", {"tenant_id": "t", "client_id": "c", "client_secret": "s"}),
    ("azure_kv", fake.AZURE, None, {"tenant_id": "t", "client_id": "c", "client_secret": "s"}),
    ("gcp_kms", "projects/p/locations/../x", None, {}), ("gcp_kms", fake.GOOGLE, None, {"service_account_json": "[]"}),
    ("vault", "http://vault.example.com/v1/transit/keys/k", "IN", {"token": "t"}), ("vault", "https://127.0.0.1:8200/v1/transit/keys/k", "IN", {"token": "t"}),
    ("vault", "https://vault.example.com/v1/../keys/k", "IN", {"token": "t"}), ("vault", "https://vault.example.com/v1/transit/keys/k", None, {"token": "t"})])
def test_what_cannot_be_right_is_refused(monkeypatch, kind, address, region, login):
    monkeypatch.setattr(settings, "ALLOWED_INTERNAL_HOSTS", "")  # the tests open this machine
    with pytest.raises(providers.Invalid):
        providers.provider(kind, address, region, login, "c")


def stored(db, table, column, key):
    return db.execute(text(f"SELECT {column}::text FROM {table} WHERE {key[0]} = :k"), {"k": key[1]}).scalar()


def test_secrets_follow_the_key_of_the_customer(api, world, aws):
    db = world.db
    dest = world.destination("postgres", {"host": "h", "password": CANARY, "password_encrypted": crypto.encrypt_secret(CANARY)})
    other = world.destination("postgres", {"host": "h", "password": CANARY})
    other.bank_id = uuid.uuid4()
    db.commit()
    of = lambda d: stored(db, "destinations", "connection_config", ("destination_id", d.destination_id))
    before = of(other)
    made = api.approves("post", "/privacy/keys", json=BODY)
    assert made.status_code == 201, made.text
    rounds.run(db)
    raw = of(dest)
    assert "gAAAA" not in raw and raw.count("ck1.") == 2 and CANARY not in raw and of(other) == before
    db.expire_all()
    assert dest.connection_config["password"] == CANARY and crypto.decrypt_secret(dest.connection_config["password_encrypted"]) == CANARY
    # A new secret is sealed with it at once.
    fresh_one = world.destination("mysql", {"host": "h", "password": CANARY})
    assert "ck1." in of(fresh_one) and "gAAAA" not in of(fresh_one)

    shown = api.asks("get", "/privacy/keys")
    assert shown.json()["keys"][0]["country"] == "IN" and shown.json()["keys"][0]["in_use"] and not shown.json()["keys"][0]["moving"]
    assert fake.AWS_LOGIN["secret_access_key"] not in shown.text and "login" not in shown.json()["keys"][0]
    assert [(p.region, p.proven, p.state) for p in places(db, world.bank)] == [("ap-south-1", True, "working")]

    # Rotated: another data key, the same clear text, and the old one is gone.
    first = db.query(CustomerDataKey).one().data_key_id
    ident = shown.json()["keys"][0]["key_reference_id"]
    assert api.approves("post", f"/privacy/keys/{ident}/rotate").status_code == 200
    assert api.approves("post", f"/privacy/keys/{ident}/rotate").status_code == 409, "the first is still being carried out"
    rounds.run(db)
    assert db.query(CustomerDataKey).one().data_key_id != first and first.hex not in of(dest)

    # And back to the key of the installation.
    assert api.approves("post", "/privacy/keys/stop").status_code == 200
    rounds.run(db)
    db.expire_all()
    assert "ck1." not in of(dest) and dest.connection_config["password"] == CANARY
    aws.off = True
    assert dest.connection_config["password"] == CANARY


def test_a_withdrawn_key_stops_this_customer_and_comes_back(api, world, aws):
    db = world.db
    conn = world.connect(world.destination("postgres", {"host": "h", "password_encrypted": crypto.encrypt_secret(CANARY)}))
    conn.source.password_encrypted = crypto.encrypt_secret(CANARY)
    db.commit()
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    rounds.run(db)
    from app.api.internal import _verify_worker_token
    from app.main import app
    app.dependency_overrides[_verify_worker_token] = lambda: "t"
    settings_of = f"/internal/connections/{conn.connection_id}/destination-settings"
    assert api.asks("get", settings_of).json()["destination"]["connection_config"]["password"] == CANARY

    aws.off = True
    later(db, minutes=2)
    rounds.run(db)
    alert = db.query(Alert).filter_by(alert_type=rounds.ALERT).one()
    assert "DisabledException" in alert.message and CANARY not in alert.message
    refused = api.asks("get", settings_of)
    assert refused.status_code == 409 and "The customer's key cannot be used" in refused.json()["detail"]
    with pytest.raises(KeyUnavailable):
        store.require(db, world.bank)
    assert api.asks("get", "/internal/privacy/suppressed", params={"connection_id": str(conn.connection_id), "reader": "t"}).status_code == 409
    from types import SimpleNamespace
    other = SimpleNamespace(bank_id=uuid.uuid4())
    assert store.usable(db, [conn, other, conn]) == [other]
    later(db, minutes=2)
    rounds.run(db)
    assert db.query(Alert).filter_by(alert_type=rounds.ALERT).count() == 1, "one alert, not one a minute"

    aws.off = False
    later(db, minutes=2)
    rounds.run(db)
    assert api.asks("get", settings_of).status_code == 200


@pytest.mark.parametrize("kind, path", [("mongodb", "/internal/workers/w/sources"), ("files_s3", "/internal/connect/sources")])
def test_readers_get_the_sources_of_everybody_whose_key_works(api, world, aws, kind, path):
    from app.api.internal import _verify_worker_token
    from app.main import app
    from app.models.source_destination import Source
    app.dependency_overrides[_verify_worker_token] = lambda: "t"
    conn = world.connect(world.destination("iceberg"))  # with a table: its key columns must not get in the way
    source = world.db.get(Source, conn.source_id)
    source.connector_definition_id, source.config = world.kind(kind, "source"), {"connect": {}}
    world.db.commit()

    def given():
        answer = api.asks("get", path)
        assert answer.status_code == 200, answer.text
        return [s["source_id"] for s in answer.json()]

    assert given() == [str(conn.source_id)]
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    rounds.run(world.db)
    assert given() == [str(conn.source_id)]
    aws.off = True
    later(world.db, minutes=2)
    rounds.run(world.db)
    assert given() == []


def test_no_answer_is_not_a_no(api, world, aws, monkeypatch):
    db = world.db
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    dest = world.destination("postgres", {"password": CANARY})
    aws.down = True
    later(db, minutes=2)
    rounds.run(db)
    assert places(db, world.bank)[0].state == "unreachable"
    db.expire_all()
    assert dest.connection_config["password"] == CANARY, "the opened key is used for some minutes"
    ident = db.query(CustomerDataKey).one().data_key_id
    store._opened[ident] = (0.0, store._opened[ident][1])  # ten minutes later
    with pytest.raises(KeyUnavailable, match="cannot be reached"):
        store.data_key(ident)


def test_a_key_that_does_not_work_or_breaks_a_rule_is_not_taken(api, world, aws, monkeypatch):
    aws.off = True
    refused = api.approves("post", "/privacy/keys", json=BODY)
    assert refused.status_code == 409 and world.db.query(KeyReference).count() == 0
    aws.off = False
    assert api.approves("post", "/privacy/keys", json={**BODY, "login": {**fake.AWS_LOGIN, "other": CANARY}}).status_code == 422
    monkeypatch.setattr(store, "CHECKS", [lambda db, bank, place: None if place.country == "DE" else "Keys must stay in Germany"])
    refused = api.approves("post", "/privacy/keys", json=BODY)
    assert refused.status_code == 422 and refused.json()["detail"] == "Keys must stay in Germany"
    store.CHECKS.clear()
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    store.CHECKS.append(lambda db, bank, place: "Keys must stay in Germany")
    later(world.db, minutes=2)
    rounds.run(world.db)
    assert places(world.db, world.bank)[0].state == "forbidden"


GERMAN = {**BODY, "name": "Key in Germany", "address": fake.ARN.replace("ap-south-1", "eu-central-1")}


def only_india(db, bank, place):
    return None if place is None or place.country == "IN" else "Keys must stay in India"


def test_a_key_that_breaks_a_new_rule_can_still_be_left(api, world, aws, monkeypatch):
    """Nobody works with it any more, but what it protects can move to a key that is allowed."""
    monkeypatch.setattr(store, "CHECKS", [])
    db = world.db
    dest = world.destination("postgres", {"password": CANARY})
    person = "a" * 64
    before = people.keys_for(db, world.bank, [person])[person].key
    db.commit()
    assert api.approves("post", "/privacy/keys", json=GERMAN).status_code == 201
    rounds.run(db)
    old = db.query(KeyReference).one().key_reference_id
    store.CHECKS.append(only_india)
    later(db, minutes=2)
    rounds.run(db)
    db.expire_all()
    assert places(db, world.bank)[0].state == "forbidden"
    alert = db.query(Alert).filter_by(alert_type=rounds.ALERT).one()
    assert "Keys must stay in India" in alert.message and "another key" in alert.message
    with pytest.raises(KeyUnavailable, match="Keys must stay in India"):
        store.require(db, world.bank)
    locked = dest.connection_config["password"]
    assert "ck1." in locked and CANARY not in locked, "it stays locked"
    db.rollback()
    assert api.approves("post", f"/privacy/keys/{old}/rotate").status_code == 409

    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    rounds.run(db)
    db.expire_all()
    store.require(db, world.bank)
    assert dest.connection_config["password"] == CANARY and people.keys_for(db, world.bank, [person])[person].key == before
    assert db.query(CustomerDataKey).one().key_reference_id != old
    assert [(p.region, p.state, p.in_use) for p in places(db, world.bank)] == [("ap-south-1", "working", True)]


def test_a_service_that_is_away_does_not_hide_a_broken_rule(api, world, aws, monkeypatch):
    monkeypatch.setattr(store, "CHECKS", [])
    assert api.approves("post", "/privacy/keys", json=GERMAN).status_code == 201
    store.CHECKS.append(only_india)
    aws.down = True
    later(world.db, minutes=2)
    rounds.run(world.db)
    assert places(world.db, world.bank)[0].state == "forbidden"
    with pytest.raises(KeyUnavailable):
        store.require(world.db, world.bank)


def test_a_rule_also_decides_on_the_key_of_the_installation(api, world, aws, monkeypatch):
    monkeypatch.setattr(store, "CHECKS", [])
    db = world.db
    dest = world.destination("postgres", {"password": CANARY})
    db.commit()
    assert api.approves("post", "/privacy/keys", json=GERMAN).status_code == 201
    rounds.run(db)
    asked = []
    store.CHECKS.append(lambda db, bank, place: asked.append((bank, place)) or ("Use a key of your own" if place is None else None))
    refused = api.approves("post", "/privacy/keys/stop")
    assert refused.status_code == 422 and refused.json()["detail"] == "Use a key of your own" and (world.bank, None) in asked
    assert db.query(CustomerDataKey).one().key_reference_id is not None
    # Where the installation's key is allowed, it is also a way out of a key that is not.
    store.CHECKS[:] = [only_india]
    later(db, minutes=2)
    rounds.run(db)
    assert places(db, world.bank)[0].state == "forbidden"
    assert api.approves("post", "/privacy/keys/stop").status_code == 200
    rounds.run(db)
    db.expire_all()
    assert dest.connection_config["password"] == CANARY and "ck1." not in stored(db, "destinations", "connection_config", ("destination_id", dest.destination_id))


def test_a_key_that_nothing_needs_any_more_is_left_alone(api, world, aws):
    """Its owner may delete it, and that is no reason to say that everything has stopped."""
    db = world.db
    world.destination("postgres", {"password": CANARY})
    db.commit()
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    rounds.run(db)
    assert api.approves("post", "/privacy/keys/stop").status_code == 200
    rounds.run(db)
    aws.off = True
    later(db, minutes=2)
    rounds.run(db)
    ref = db.query(KeyReference).one()
    assert not ref.active and ref.login_encrypted is None and places(db, world.bank) == []
    assert db.query(Alert).filter_by(alert_type=rounds.ALERT).count() == 0


def test_a_new_login_must_open_what_is_there(api, world, aws):
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    ident = world.db.query(KeyReference).one().key_reference_id
    aws.versions[0], good = fake.Aws().versions[0], aws.versions[0]
    assert api.approves("put", f"/privacy/keys/{ident}/login", json={"login": fake.AWS_LOGIN}).status_code == 409
    aws.versions[0] = good
    assert api.approves("put", f"/privacy/keys/{ident}/login", json={"login": {"role_arn": "arn:aws:iam::1:role/x"}}).status_code == 200
    assert ("role", str(world.bank)) in aws.calls


def test_keys_of_people(api, world, aws):
    db, one, two = world.db, "a" * 64, "b" * 64
    conn = world.connect(world.destination("postgres"))
    db.commit()
    ask = lambda *who: api.asks("post", "/internal/keys/people", json={"connection_id": str(conn.connection_id), "people": list(who)})
    got = ask(one, two, one).json()
    assert got["keys"][0] == got["keys"][2] != got["keys"][1] and got["hash_key"]
    assert ask(one).json()["keys"][0] == got["keys"][0] and ask("not a hash").status_code == 422

    # The keys follow the customer's key and stay the same.
    assert api.approves("post", "/privacy/keys", json=BODY).status_code == 201
    rounds.run(db)
    assert db.query(CustomerDataKey).count() == 1 and {k.data_key_id for k in db.query(PersonKey)} == {db.query(CustomerDataKey).one().data_key_id}
    assert ask(one).json()["keys"][0] == got["keys"][0]

    # Readers: a second person agrees, the use is counted, and a destroyed key opens nothing.
    import base64
    value = sealed.seal(got["keys"][0]["id"], base64.b64decode(got["keys"][0]["key"]), CANARY)
    other = sealed.seal(got["keys"][1]["id"], base64.b64decode(got["keys"][1]["key"]), "two")
    reader = api.asks("post", "/privacy/key-readers", json={"name": "Reports"}).json()
    read = lambda: api.asks("post", "/public/keys/read", json={"values": [value, other, "plain"]}, headers={"Authorization": f"Bearer {reader['token']}"})
    assert read().status_code == 403
    assert api.asks("post", f"/privacy/key-readers/{reader['key_reader_id']}/approve").status_code == 403
    assert api.approves("post", f"/privacy/key-readers/{reader['key_reader_id']}/approve").status_code == 200
    assert read().json()["values"] == [CANARY, "two", "plain"]
    opened = api.asks("post", "/internal/keys/open", json={"token": reader["token"], "ids": [got["keys"][0]["id"], str(uuid.uuid4())]}).json()
    assert opened["keys"] == {got["keys"][0]["id"]: got["keys"][0]["key"]} and len(opened["missing"]) == 1
    assert people.destroy(db, world.bank, [one], None) == 1
    db.commit()
    assert read().json()["values"] == [None, "two", "plain"]
    assert ask(one).json()["keys"][0]["id"] != got["keys"][0]["id"]
    db.execute(text("UPDATE key_readers SET used_at = now() - interval '6 minutes'"))
    rounds.count_uses(db)
    used = db.execute(text("SELECT body FROM evidence WHERE kind = 'person_values_opened'")).scalar()
    assert '"keys":4' in used and one not in used
    assert api.approves("delete", f"/privacy/key-readers/{reader['key_reader_id']}").status_code == 200
    assert read().status_code == 403


@pytest.mark.parametrize("path", ["read", "hash"])
def test_nobody_reads_without_the_token_of_a_reader(api, world, path):
    for headers in ({}, {"Authorization": "Bearer "}, {"Authorization": "Bearer rk_of-nobody"}):
        assert api.asks("post", f"/public/keys/{path}", json={"values": ["plain"]}, headers=headers).status_code == 403


def test_a_key_of_another_customer_stays_closed(api, world, db):
    with store.using(db):
        mine = people.keys_for(db, world.bank, ["a" * 64])["a" * 64]
        theirs = people.keys_for(db, uuid.uuid4(), ["a" * 64])["a" * 64]
    assert mine.key != theirs.key and people.open_keys(db, world.bank, [mine.key_id, theirs.key_id]) == {mine.key_id: mine.key}


def test_every_place_of_a_secret_is_looked_through():
    """Code that encrypts writes only to tables that ``rewrap`` moves, or that belong to the installation."""
    moved = {t.name for t in rewrap.tables()}
    assert {"sources", "destinations", "evidence_anchors", "privacy_intakes", "erasure_requests", "cost_logins",
            "search_outside_stores"} <= moved
    assert "notification_channels" not in moved, "the alert that the key does not work could not be sent"
