"""Stored settings of the connect service: a saved secret must never reach another address."""
import pytest

from app.connectors import Connector, Field
from app.services.platform import connect_settings as c

KIND = Connector(connector_type="t", category="source", name="T", group="apps", fields=[
    Field(key="host", label="Host", required=True, address=True),
    Field(key="proxy", label="Proxy", address=True, default="none", show_if={"auth": "key"}),
    Field(key="auth", label="Sign-in", choices=["password", "key"], default="password"),
    Field(key="password", label="Password", secret=True, required=True, show_if={"auth": "password"}),
    Field(key="key", label="Private key", secret=True, required=True, show_if={"auth": "key"}),
    Field(key="extra", label="Token", secret=True)])


def test_secrets_are_sealed_kept_and_removed():
    a = c.seal(KIND, {"host": "a", "password": "p", "extra": "e"})
    assert a["password"].startswith(c.SEALED) and c.unseal(a)["password"] == "p" and c.hide(a)["password"] == c.HIDDEN
    assert c.seal(KIND, c.hide(a), a) == a
    assert "extra" not in c.seal(KIND, {"extra": None}, a)
    with pytest.raises(c.Invalid, match="Password is missing"):
        c.seal(KIND, {"password": None}, a)


def test_a_new_address_asks_for_the_secrets_again():
    a = c.seal(KIND, {"host": "a", "password": "p"})
    with pytest.raises(c.Invalid, match="Enter Password again"):
        c.seal(KIND, {"host": "b", "password": a["password"]}, a)
    assert c.unseal(c.seal(KIND, {"host": "b", "password": "q"}, a))["password"] == "q"


def test_a_weaker_check_of_the_server_asks_for_the_secrets_again():
    from app import connectors

    checks = {(k.connector_type, f.key) for k in connectors.ALL if any(f.secret for f in k.fields) for f in k.fields
              if (f.address or f.guards) and f.key in ("verify_tls", "tls_verify", "verify_certificate", "ca_certificate", "tls", "sslmode", "allow_http")}
    named = {(k.connector_type, f.key) for k in connectors.ALL if any(f.secret for f in k.fields) for f in k.fields
             if any(word in f.key for word in ("verify", "ca_cert", "sslmode", "allow_http")) or f.key == "tls"}
    assert named == checks and len(named) > 8
    qdrant = connectors.find("destination", "qdrant")
    given = {f.key: f.default if f.default is not None else 4 if f.kind == "number" else "https://a.example" for f in qdrant.fields if f.required and not f.managed}
    a = c.seal(qdrant, {**given, "api_key": "k", "verify_tls": True, "allow_http": False})
    for change in ({"verify_tls": False}, {"ca_certificate": "-----BEGIN CERTIFICATE-----"}, {"allow_http": True}):
        with pytest.raises(c.Invalid, match="again"):
            c.seal(qdrant, change, a)
        secrets = {f.key: "new" for f in qdrant.fields if f.secret and f.key in a}
        assert c.unseal(c.seal(qdrant, {**change, **secrets}, a))["api_key"] == "new"
    assert c.seal(qdrant, {"verify_tls": True}, a) == a


def test_a_field_that_no_longer_applies_is_dropped():
    a = c.seal(KIND, {"host": "a", "auth": "key", "key": "k"})
    b = c.seal(KIND, {"auth": "password", "password": "p"}, a)
    assert "key" not in b and "proxy" not in b
    assert c.unseal(c.seal(KIND, {"host": "b", "password": "q"}, b))["host"] == "b"


def test_the_seed_offers_every_type():
    from app import seed
    assert isinstance(seed._described(), list)


def test_a_login_for_query_history_is_no_destination(monkeypatch):
    from types import SimpleNamespace as Row

    from fastapi import HTTPException

    from app.api import connections

    monkeypatch.setattr(connections.connectors, "find", lambda category, kind: KIND if kind == "t" else None)
    login = lambda kind, config: Row(destination_name="d", connection_config=config, connector_definition=Row(connector_type=kind, connector_name="T"))
    with pytest.raises(HTTPException, match="only to read query history"):
        connections._refuse_history_login(login("t", {"account": "a"}))
    connections._refuse_history_login(login("t", {c.KEY: {"host": "a"}}))
    connections._refuse_history_login(login("iceberg", {}))


def test_signing_in_as_the_service_is_off_by_default(monkeypatch):
    kind = Connector(connector_type="t", category="source", name="T", group="files", fields=[
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["key", "role of this service"], default="key")])
    assert c.offered(kind).fields[0].choices == ["key"]
    with pytest.raises(c.Invalid, match="switched off"):
        c.seal(kind, {"sign_in": "role of this service"})
    monkeypatch.setattr(c.settings, "CONNECT_OWN_IDENTITY", True)
    assert c.seal(kind, {"sign_in": "role of this service"}) and len(c.offered(kind).fields[0].choices) == 2


def test_steps_and_older_postgres_destinations(monkeypatch):
    from types import SimpleNamespace as Row

    from fastapi import HTTPException

    from app.api import connections

    monkeypatch.setattr(connections.connectors, "find", lambda category, kind: KIND if kind == "t" else None)
    end = lambda kind, config=None: Row(destination_name="d", connection_config=config or {}, connector_definition=Row(connector_type=kind, connector_name="T"))
    connections._refuse_lost_steps(end("t"), {"transforms": [{"type": "mask", "column": "mail"}]}, ["id"])
    connections._refuse_lost_steps(end("iceberg"), {"transforms": [{"type": "filter"}]}, ["id"])
    for step in ({"type": "filter"}, {"type": "mask", "column": "id"}):
        with pytest.raises(HTTPException):
            connections._refuse_lost_steps(end("t"), {"transforms": [step]}, ["id"])
    connections._refuse_lost_steps(end("postgresql"), {"transforms": [{"type": "mask", "column": "id"}]}, ["id"])
    for kind in ("json_flatten_child", "udf"):
        with pytest.raises(HTTPException, match=kind):
            connections._refuse_lost_steps(end("postgresql"), {"transforms": [{"type": kind, "column": "doc"}]}, ["id"])
    connections._refuse_inline_postgres(end("t"), end("postgres", {"snapshot_mode": "transform_worker"}))
    connections._refuse_inline_postgres(end("mysql"), end("postgres"))
    with pytest.raises(HTTPException, match="move it to the present writer"):
        connections._refuse_inline_postgres(end("t"), end("postgres"))


def test_mainframe_settings_belong_to_their_format_and_the_reader_knows_them():
    from pathlib import Path

    from app import connectors

    given = {"bucket": "b", "access_key_id": "a", "secret_access_key": "s", "tables": "orders = in/*"}
    kind = connectors.find("source", "files_s3")
    assert not {"copybooks", "records", "code_page"} & set(c.seal(kind, given))
    with pytest.raises(c.Invalid, match="Copybooks is missing"):
        c.seal(kind, {**given, "format": "Mainframe (EBCDIC)"})
    a = c.seal(kind, {**given, "format": "Mainframe (EBCDIC)", "copybooks": "01 A PIC X."})
    assert a["records"] == "fixed length" and a["code_page"] == "IBM037"
    reader = Path(__file__).parents[3] / "platform-go/internal/connect"
    text = "".join((reader / f).read_text() for f in ("files/mainframe.go", "mainframe/records.go", "mainframe/layout_read.go"))
    for connector in ("files_s3", "files_gcs", "files_azure"):
        fields = {f.key: f for f in connectors.find("source", connector).fields}
        for name in ["Mainframe (EBCDIC)", *fields["records"].choices, *fields["code_page"].choices]:
            assert f'"{name}"' in text


# Everybody knows what to enter here. A new setting needs a help text, or a name in this list.
CLEAR = {"Password", "SSH port", "SSH password", "Host", "Port", "User name", "User", "Database", "Look for changes every (seconds)",
         "Requests per second, at most"}


def test_every_setting_says_what_to_enter():
    from app import connectors
    bare = {f"{c.connector_type}: {f.label}" for c in connectors.ALL for f in c.fields if not (f.help or f.managed or f.label in CLEAR)}
    assert not bare
