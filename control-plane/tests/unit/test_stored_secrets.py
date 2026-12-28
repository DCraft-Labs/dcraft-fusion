"""Secrets inside the JSON settings: encrypted in the database, never in an answer, whatever they are called."""
import importlib.util
import json
from pathlib import Path

import pytest
from fastapi import HTTPException
from sqlalchemy import text

from app.models.source_destination import Destination, Source
from app.schemas.destination import DestinationResponse
from app.utils import crypto, stored_secrets
from app.utils.config_merge import redact_destination_config, redact_source_config, strip_secrets
from tests.unit.capture_db import needs_db, world  # noqa: F401

C = "canary-7f3a"
SETTINGS = {
    "password": C, "aws_secret_access_key": C, "gcp_credentials_json": {"client_email": "a@b", "private_key": C}, "somethingNobodyKnows": C,
    "pin": 73577357, "s3_proxy_uri": f"http://proxy:{C}@proxy.example:3128", "catalog_uri": f"https://lake.example/api?token={C}",
    "sql_catalog_uri": f"postgresql://u:{C}@db/x", "extra_hosts": f"u:{C}@m1:27017", "extra_uri_params": f"appName=dcraft&authMechanismProperties=AWS_SESSION_TOKEN:{C}",
    "ssh_config": {"tunnel_host": "bastion", "tunnel_password": C, "other": [C, {"deep": C}]}, "ssl_config": {"ssl_ca": "CA", "ssl_key": C},
    "cdc": {"enabled": True, "replication_config": {"slot_name": "s", "api_key": C}},
    "host": "db", "port": 5432, "warehouse": "abfss://files@account.example/x", "nessie_uri": "https://nessie.example/api/v2", "readers": ["athena"],
    "aws_access_key_id": "AKIA", "sse_kms_key_id": "arn:aws:kms:x", "old_streams": True, "schema_mapping": {"password": "public"},
}
CLEAR = ("host", "port", "warehouse", "nessie_uri", "readers", "aws_access_key_id", "sse_kms_key_id", "old_streams", "schema_mapping")


def holds(value, *more):
    found = json.dumps(value, default=str)
    return any(secret in found for secret in (C, "73577357", *more))


@pytest.mark.parametrize("show", [redact_source_config, redact_destination_config, strip_secrets])
def test_no_answer_holds_a_secret(show):
    assert not holds(show(SETTINGS)), "a secret came back"
    assert {k: show(SETTINGS)[k] for k in CLEAR} == {k: SETTINGS[k] for k in CLEAR}


def test_what_is_shown_says_where_it_leads():
    seen = redact_destination_config(SETTINGS)
    assert seen["s3_proxy_uri"] == "http://proxy.example:3128" and seen["catalog_uri"] == "https://lake.example/api?********"
    assert seen["extra_hosts"] == "m1:27017" and seen["extra_uri_params"] == "appName=dcraft&authMechanismProperties=********"
    assert seen["somethingNobodyKnows"] == "********" and "password_encrypted" not in seen and "aws_secret_access_key" not in seen


def test_the_schema_of_the_api_uses_it():
    fields = DestinationResponse.redact_config(SETTINGS)
    assert not holds(fields)


def test_nothing_clear_is_stored_and_everything_comes_back():
    stored = stored_secrets.seal({**SETTINGS, "connect": {"token": "sealed:x"}, "password_encrypted": "gAAAAx"})
    assert not holds(stored), "a secret would be stored in clear"
    assert stored["connect"] == {"token": "sealed:x"} and stored["password_encrypted"] == "gAAAAx"
    assert {k: stored[k] for k in CLEAR} == {k: SETTINGS[k] for k in CLEAR}
    assert stored_secrets.unseal(stored) == {**SETTINGS, "connect": {"token": "sealed:x"}, "password_encrypted": "gAAAAx"}


def test_rows_from_before_are_read_as_they_are():
    assert stored_secrets.unseal(SETTINGS) == SETTINGS


def test_a_value_that_looks_encrypted_is_only_a_value():
    """Otherwise somebody who saw the database could have a secret opened by saving its text as their own setting."""
    taken = stored_secrets.seal({"password": C})["password"]
    assert stored_secrets.unseal(stored_secrets.seal({"password": taken})) == {"password": taken}


def test_another_key_loses_nothing(monkeypatch):
    stored = stored_secrets.seal({"tunnel_password": C})
    right = crypto.settings.ENCRYPTION_KEY
    monkeypatch.setattr(crypto.settings, "ENCRYPTION_KEY", "another key for this test")
    read = stored_secrets.unseal(stored)
    again = stored_secrets.seal({**read, "tunnel_host": "h"})
    assert again == {**stored, "tunnel_host": "h"}
    monkeypatch.setattr(crypto.settings, "ENCRYPTION_KEY", right)
    assert stored_secrets.unseal(again)["tunnel_password"] == C


def test_a_form_that_sends_back_what_it_was_shown_changes_nothing():
    assert stored_secrets.keep_hidden(SETTINGS, stored_secrets.shown(SETTINGS)) == SETTINGS
    changed = stored_secrets.keep_hidden(SETTINGS, {**stored_secrets.shown(SETTINGS), "s3_proxy_uri": "http://other.example"})
    assert changed == {**SETTINGS, "s3_proxy_uri": "http://other.example"}
    with pytest.raises(HTTPException) as refused:
        stored_secrets.keep_hidden(SETTINGS, {"catalog_uri": "https://other.example/api?********"})
    assert "catalog_uri" in refused.value.detail


def raw(db, table):
    return db.execute(text(f"SELECT to_jsonb(t) FROM {table} t")).scalars().all()


@pytest.fixture
def rows(world):  # noqa: F811
    return world.db.get(Source, world.source()), world.db.get(Destination, world.destination())


@needs_db
def test_the_database_holds_no_secret(world, rows):  # noqa: F811
    source, destination = rows
    source.ssh_config, source.ssl_config, source.config = SETTINGS["ssh_config"], SETTINGS["ssl_config"], SETTINGS
    destination.connection_config = SETTINGS
    world.db.commit()
    assert not holds(raw(world.db, "sources") + raw(world.db, "destinations")), "a secret is stored in clear"
    world.db.expire_all()
    assert source.config == SETTINGS and source.ssh_config == SETTINGS["ssh_config"] and destination.connection_config == SETTINGS
    kind = type(destination)
    assert world.db.query(kind).filter(kind.connection_config["old_streams"].astext == "true").count() == 1
    assert world.db.query(kind).filter(~kind.connection_config.has_key("connect"), kind.destination_id == destination.destination_id).count() == 1  # noqa: W601


@pytest.fixture
def migration(world, rows, monkeypatch):  # noqa: F811
    path = next(Path(__file__).parents[3].glob("migrations/versions/o1a000000016_*.py"))
    spec = importlib.util.spec_from_file_location("secrets_in_settings", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    monkeypatch.setattr(module.op, "get_bind", lambda: world.db.connection(), raising=False)
    for table, column in (("sources", "ssh_config"), ("sources", "config"), ("destinations", "connection_config")):
        world.db.execute(text(f"UPDATE {table} SET {column} = CAST(:v AS JSONB)"), {"v": json.dumps(SETTINGS)})
    return module


@needs_db
def test_the_migration_converts_existing_rows_and_can_run_again(world, rows, migration):  # noqa: F811
    assert holds(raw(world.db, "sources"))
    migration.upgrade()
    once = raw(world.db, "sources") + raw(world.db, "destinations")
    assert not holds(once), "a secret stayed in clear"
    migration.upgrade()
    assert raw(world.db, "sources") + raw(world.db, "destinations") == once
    world.db.expire_all()
    assert rows[0].config == SETTINGS and rows[1].connection_config == SETTINGS
    # One that stopped half-way: a value in clear beside encrypted ones
    world.db.execute(text("UPDATE sources SET config = config || CAST(:v AS JSONB)"), {"v": json.dumps({"password": C})})
    migration.upgrade()
    assert not holds(raw(world.db, "sources"))
    world.db.expire_all()
    assert rows[0].config == SETTINGS
    migration.downgrade()
    assert raw(world.db, "sources")[0]["config"] == SETTINGS


@needs_db
def test_a_migration_that_stops_half_way_leaves_a_working_installation_and_can_go_on(world, rows, migration, monkeypatch):  # noqa: F811
    convert, done = migration.seal_rest, []

    def breaks_after_two(value):
        if len(done) == 2:
            raise OSError("the database went away")
        done.append(1)
        return convert(value)

    monkeypatch.setattr(migration, "seal_rest", breaks_after_two)
    with pytest.raises(OSError):
        migration.upgrade()
    half = raw(world.db, "sources") + raw(world.db, "destinations")
    assert holds(half) and stored_secrets.PREFIX in json.dumps(half), "nothing, or everything, was converted"
    # What was converted and what was not are read alike, so the program works in this state.
    world.db.commit()
    world.db.expire_all()
    assert rows[0].config == SETTINGS and rows[0].ssh_config == SETTINGS and rows[1].connection_config == SETTINGS
    monkeypatch.setattr(migration, "seal_rest", convert)
    migration.upgrade()
    assert not holds(raw(world.db, "sources") + raw(world.db, "destinations")), "a secret stayed in clear"
    world.db.expire_all()
    assert rows[0].config == SETTINGS and rows[1].connection_config == SETTINGS


@needs_db
def test_the_migration_stops_with_the_wrong_key(world, migration, monkeypatch):  # noqa: F811
    world.db.execute(text("UPDATE sources SET password_encrypted = :p"), {"p": crypto.encrypt_secret("x")})
    monkeypatch.setattr(crypto.settings, "ENCRYPTION_KEY", "another key for this test")
    before = raw(world.db, "sources")
    with pytest.raises(RuntimeError, match="ENCRYPTION_KEY"):
        migration.upgrade()
    assert raw(world.db, "sources") == before
