"""The TLS settings reach the drivers, are never weakened in silence, and leave no key behind."""
import glob
import os
import socket
import ssl
import struct
import tempfile
import threading
from types import SimpleNamespace

import pytest

from app.api import destination_checks, sources
from app.services.platform import capture_tunnel, mongo_options
from app.utils import db_tester, db_tls
from tests.unit.pem import CERT, KEY

STRICT = {"ssl_mode": "verify-full", "ssl_ca": CERT, "ssl_cert": CERT, "ssl_key": KEY}


class Stop(Exception):
    pass


@pytest.fixture
def postgres(made_up_servers, monkeypatch):
    """What psycopg2 was asked for, and whether its files were there."""
    asked = []

    def connect(**given):
        asked.append({**given, "files": [open(given[k]).read().strip() for k in ("sslrootcert", "sslcert", "sslkey") if k in given]})
        raise Stop("asked")

    monkeypatch.setattr("psycopg2.connect", connect)
    monkeypatch.setattr(tempfile, "tempdir", None)
    return asked


@pytest.fixture
def no_files(tmp_path, monkeypatch):
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    yield
    assert not glob.glob(f"{tmp_path}/*"), "a certificate or key stayed on the disk"


AT = ("db", 5432, "d", "u", "p")


@pytest.mark.parametrize("call", [
    lambda: db_tester.test_connection("postgres", *AT, True, STRICT),
    lambda: sources._discover_database_schemas("postgres", *AT, True, STRICT),
    lambda: sources._get_table_schema("postgres", *AT, "public", "t", True, STRICT),
    lambda: destination_checks._test_database_connection(DESTINATION),
    lambda: destination_checks._validate_write_permissions(DESTINATION),
], ids=["test", "discovery", "table", "destination", "destination-write"])
def test_postgres_gets_all_settings_everywhere(postgres, no_files, call):
    call()
    assert postgres[0]["sslmode"] == "verify-full"
    assert postgres[0]["files"] == [CERT.strip(), CERT.strip(), KEY.strip()]


DESTINATION = SimpleNamespace(connector_definition=SimpleNamespace(connector_type="postgres"),
                              connection_config={"host": "db", "ssl_enabled": True, "ssl_config": STRICT})


def test_without_a_ca_the_known_ones_are_used(postgres):
    db_tester.test_connection("postgres", *AT, True, {"ssl_mode": "verify-ca"})
    assert "BEGIN CERTIFICATE" in postgres[0]["files"][0]


@pytest.mark.parametrize("mode,ca,verify,names", [
    ("require", None, ssl.CERT_NONE, False), ("prefer", None, ssl.CERT_NONE, False), ("require", CERT, ssl.CERT_REQUIRED, False),
    ("verify-ca", None, ssl.CERT_REQUIRED, False), ("verify_ca", CERT, ssl.CERT_REQUIRED, False),
    ("verify-full", None, ssl.CERT_REQUIRED, True), ("VERIFY-FULL", CERT, ssl.CERT_REQUIRED, True)])
def test_how_well_mysql_checks_the_server(no_files, mode, ca, verify, names):
    made = db_tls.context(True, {"ssl_mode": mode, "ssl_ca": ca, "ssl_cert": CERT, "ssl_key": KEY})
    assert (made.verify_mode, made.check_hostname) == (verify, names)


def test_no_tls_when_it_is_off():
    assert db_tls.context(True, {"ssl_mode": "disable"}) is None and db_tls.context(False, STRICT) is None


@pytest.mark.parametrize("config,says", [({"ssl_mode": "strict"}, "not known"), ({"ssl_ca": "/etc/passwd"}, "PEM"),
                                         ({"ssl_cert": CERT}, "private key"), ({"ssl_key": KEY}, "private key")])
def test_what_cannot_be_used_is_refused(config, says):
    for kind in ("mysql", "postgres"):
        ok, message, _ = db_tester.test_connection(kind, *AT, True, config)
        assert not ok and says in message and KEY[40:60] not in message


@pytest.mark.parametrize("kind", ["mysql", "postgres", "mongodb"])
def test_an_unknown_mode_is_refused_before_it_is_saved(kind):
    assert "not known" in capture_tunnel.why_not(kind, None, True, {"ssl_mode": "strict"})
    assert capture_tunnel.why_not(kind, None, False, {"ssl_mode": "strict"}) is None


def test_mongodb_knows_every_spelling_of_strict():
    files = []
    assert mongo_options._tls({"ssl_mode": "verify_full"}, files)["tlsAllowInvalidCertificates"] is False


@pytest.fixture
def plain_mysql():
    """A MySQL server, or somebody in between, that says it has no TLS."""
    got = []
    listener = socket.create_server(("127.0.0.1", 0))

    def serve():
        connection, _ = listener.accept()
        capabilities = 0xFFFFFFFF & ~0x800  # everything but CLIENT_SSL
        greeting = (b"\x0a8.4.0\x00" + struct.pack("<I", 1) + b"12345678\x00" + struct.pack("<HBHH", capabilities & 0xFFFF, 45, 2, capabilities >> 16)
                    + bytes([21]) + b"\x00" * 10 + b"123456789012\x00" + b"caching_sha2_password\x00")
        connection.sendall(struct.pack("<I", len(greeting))[:3] + b"\x00" + greeting)
        connection.settimeout(2)
        try:
            got.append(connection.recv(4096))
        except OSError:
            pass
        connection.close()

    threading.Thread(target=serve, daemon=True).start()
    yield listener.getsockname()[1], got
    listener.close()


def test_mysql_sends_no_login_to_a_server_without_tls(plain_mysql):
    port, got = plain_mysql
    ok, message, _ = db_tester.test_connection("mysql", "127.0.0.1", port, "d", "canary-user", "p", True, {"ssl_mode": "require"})
    assert not ok and "TLS" in message
    assert not any(b"canary-user" in part for part in got)


def test_nothing_of_this_reads_a_file_of_the_server():
    with pytest.raises(db_tls.BadSettings):
        db_tls.context(True, {"ssl_ca": os.devnull})
