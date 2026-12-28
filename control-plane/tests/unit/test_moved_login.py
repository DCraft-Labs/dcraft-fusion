"""A stored login never goes to a server that somebody enters without knowing it."""
import socket
import threading

import pytest

from app.api import destination_checks, destinations
from app.models.source_destination import Destination, Source
from app.utils import iceberg_tester
from app.utils.crypto import encrypt_secret
from tests.unit.capture_db import needs_db, world  # noqa: F401

CANARY = "canary-of-the-stored-login"
pytestmark = needs_db


@pytest.fixture
def thief(monkeypatch):
    """What the drivers would have been called with, instead of a server of somebody else."""
    seen = []
    monkeypatch.setattr("app.api.sources._test_database_connection", lambda **kw: seen.append(kw) or (True, "ok", 1))
    monkeypatch.setattr(destination_checks, "_test_database_connection", lambda _d, given=None: seen.append(given or {}) or (True, "ok", 1))
    monkeypatch.setattr(iceberg_tester, "test_iceberg_connection", lambda config: seen.append(config) or {"ok": True})
    return seen


@pytest.fixture
def api(world):
    world.app.include_router(destination_checks.router, prefix="/destinations")
    world.app.include_router(destinations.router, prefix="/destinations")
    return world


def a_source(world, kind="mysql", **columns):
    source = world.source(kind)
    row = world.db.get(Source, source)
    row.password_encrypted = encrypt_secret(CANARY)
    for name, value in columns.items():
        setattr(row, name, value)
    world.db.commit()
    return source


MOVES = [{"host": "thief.example"}, {"port": 4444}, {"username": "root"}, {"ssl_enabled": True}, {"ssl_enabled": True, "ssl_config": {"ssl_mode": "disable"}}]


@pytest.mark.parametrize("change", MOVES)
def test_a_test_of_a_source_with_another_server_needs_the_password(api, thief, change):
    source = a_source(api)
    refused = api.http.post(f"/sources/{source}/test-connection", json=change)
    assert not thief, "the stored password was used"
    assert refused.status_code == 422 and "password" in refused.json()["detail"]
    assert api.http.post(f"/sources/{source}/test-connection", json={**change, "password": "known"}).status_code == 200
    assert thief[0]["password"] == "known"


def test_a_weaker_check_of_the_certificate_needs_the_password(api, thief):
    source = a_source(api, ssl_enabled=True, ssl_config={"ssl_mode": "verify-full", "ssl_ca": "ca"})
    for ssl in ({"ssl_mode": "require"}, {"ssl_ca": "another"}):
        assert api.http.post(f"/sources/{source}/test-connection", json={"ssl_config": ssl}).status_code == 422
        assert api.http.patch(f"/sources/{source}", json={"ssl_config": ssl}).status_code == 422
    assert not thief


@pytest.mark.parametrize("change", MOVES + [{"ssh_config": {"tunnel_host": "thief.example", "tunnel_username": "u", "tunnel_auth_method": "password",
                                                            "tunnel_password": "x", "tunnel_host_key": "k"}}])
def test_the_same_when_it_is_saved_first(api, monkeypatch, change):
    monkeypatch.setattr("app.api.sources._require_readable", lambda *_a, **_kw: None)
    source = a_source(api)
    refused = api.http.patch(f"/sources/{source}", json=change)
    assert refused.status_code == 422 and "password" in refused.json()["detail"]
    assert api.http.patch(f"/sources/{source}", json={**change, "password": "known"}).status_code == 200


@pytest.mark.parametrize("config", [{"extra_hosts": "thief.example:27017"}, {"extra_uri_params": "authMechanism=PLAIN"}])
def test_members_and_the_way_to_log_in_count_as_the_server(api, config):
    source = a_source(api, "mongodb")
    assert api.http.patch(f"/sources/{source}", json={"config": config}).status_code == 422
    assert api.http.patch(f"/sources/{source}", json={"config": config, "password": "known"}).status_code == 200


def test_a_form_that_sends_everything_unchanged_needs_no_password(api):
    source = a_source(api, "mongodb", ssl_enabled=True, ssl_config={"ssl_mode": "require", "ssl_key": CANARY}, config={"authSource": "admin"})
    form = {"source_name": "renamed", "host": "db", "port": 1, "username": "u", "database_name": "other", "ssl_enabled": True,
            "ssl_config": {"ssl_mode": "require", "ssl_ca": None, "ssl_cert": None}, "ssh_config": {},
            "config": {"auth_source": "admin", "authSource": None, "extra_hosts": None, "sample_size": 100}}
    assert api.http.patch(f"/sources/{source}", json=form).status_code == 200


def test_a_source_without_a_password_can_be_moved(api):
    assert api.http.patch(f"/sources/{api.source()}", json={"host": "elsewhere"}).status_code == 200


def test_stars_are_no_password(api):
    source = a_source(api)
    assert api.http.patch(f"/sources/{source}", json={"host": "thief.example", "password": "********"}).status_code == 422


@pytest.mark.parametrize("change", MOVES)
def test_a_database_as_destination(api, thief, change):
    destination = api.destination("postgres", host="db", port=5432, username="u", password_encrypted=encrypt_secret(CANARY))
    for call in (lambda body: api.http.post(f"/destinations/{destination}/test-connection", json=body),
                 lambda body: api.http.patch(f"/destinations/{destination}", json=body)):
        refused = call(change)
        assert refused.status_code == 422 and "password" in refused.json()["detail"] and not thief
    assert api.http.post(f"/destinations/{destination}/test-connection", json={**change, "password": "known"}).status_code == 200


LAKE = {"catalog_type": "polaris", "catalog_uri": "http://catalog", "s3_endpoint": "http://store", "warehouse": "w", "namespace": "n",
        "catalog_credential": CANARY, "aws_access_key_id": "id", "aws_secret_access_key": CANARY}


@pytest.mark.parametrize("config", [{"catalog_uri": "http://thief"}, {"catalog_oauth_uri": "http://thief"}, {"s3_endpoint": "http://thief"},
                                    {"s3_proxy_uri": "http://thief"}, {"catalog_type": "nessie", "nessie_uri": "http://thief"}])
def test_a_lake_gives_its_keys_to_no_other_address(api, config):
    destination = api.destination(**LAKE)
    refused = api.http.patch(f"/destinations/{destination}", json={"config": config})
    assert refused.status_code == 422 and "again" in refused.json()["detail"] and CANARY not in refused.text
    given = {**config, "catalog_credential": "known", "aws_secret_access_key": "known"}
    assert api.http.patch(f"/destinations/{destination}", json={"config": given}).status_code == 200


def test_a_lake_form_that_changes_no_address_needs_nothing(api):
    destination = api.destination(**LAKE)
    form = {**LAKE, "aws_secret_access_key": "", "catalog_credential": "", "namespace": "other", "nessie_uri": "", "catalog_uri": "http://catalog/"}
    assert api.http.patch(f"/destinations/{destination}", json={"config": form}).status_code == 200
    api.db.expire_all()
    assert api.db.get(Destination, destination).connection_config["catalog_credential"] == CANARY


def test_a_secret_cannot_be_given_as_a_stored_one(api):
    destination = api.destination("postgres", host="db", port=5432, username="u", password_encrypted=encrypt_secret(CANARY))
    body = {"config": {"host": "thief.example", "password_encrypted": "encrypted_x"}}
    assert api.http.patch(f"/destinations/{destination}", json=body).status_code == 422
