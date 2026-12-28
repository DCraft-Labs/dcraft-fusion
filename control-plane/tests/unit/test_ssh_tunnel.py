import io
import socket

import paramiko
import pytest

from app.services.platform import capture_tunnel, connect_settings
from app import connectors
from app.config import settings
from app.utils import ssh_tunnel
from tests.unit.ssh_server import SshServer, echo


@pytest.fixture
def server():
    made = SshServer()
    yield made
    made.listener.close()


@pytest.fixture(autouse=True)
def loaded_by_capture(monkeypatch):
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mongodb,mysql,postgres")


def _talk(ssh, target):
    with ssh_tunnel.source_tunnel(ssh, "127.0.0.1", target) as address:
        with socket.create_connection(address, timeout=5) as connection:
            connection.sendall(b"hello")
            return connection.recv(5)


def _pem(key, passphrase=None):
    out = io.StringIO()
    key.write_private_key(out, password=passphrase)
    return out.getvalue()


def test_the_database_is_reached_through_a_confirmed_server(server):
    with echo() as target:
        assert _talk(server.settings(), target) == b"hello"
        key = server.settings(tunnel_auth_method="key", tunnel_private_key=_pem(server.user_key, "words"), tunnel_passphrase="words", tunnel_password=None)
        assert _talk(key, target) == b"hello"


def test_a_database_that_the_server_cannot_reach_is_named(server):
    server.closed = True
    with pytest.raises(ssh_tunnel.TunnelFailed, match="cannot reach 127.0.0.1:1$"):
        _talk(server.settings(), 1)


def test_without_an_ssh_server_the_address_stays():
    with ssh_tunnel.source_tunnel({}, "db", 5432) as address:
        assert address == ("db", 5432)


def test_nothing_is_sent_to_a_server_with_another_key(server):
    confirmed = f"{server.key.get_name()} {paramiko.ECDSAKey.generate().get_base64()}"
    shown = ssh_tunnel.read_host_key("127.0.0.1", server.port)
    with pytest.raises(ssh_tunnel.TunnelFailed, match="another key") as found:
        _talk(server.settings(tunnel_host_key=confirmed), 1)
    assert shown.fingerprint in str(found.value) and server.passwords == []


def test_a_server_that_nobody_confirmed_is_not_called(server):
    ok, message, _ = ssh_tunnel.check(server.settings(tunnel_host_key=None))
    assert not ok and "not confirmed" in message and server.passwords == []


def test_a_wrong_login_says_so_without_the_password(server):
    ok, message, _ = ssh_tunnel.check(server.settings(tunnel_password="wrong-one"))
    assert not ok and "refused the login" in message and "wrong-one" not in message


def test_an_unreadable_private_key_is_not_repeated(server):
    ok, message, _ = ssh_tunnel.check(server.settings(tunnel_auth_method="key", tunnel_private_key="SECRETTEXT"))
    assert not ok and "cannot be read" in message and "SECRETTEXT" not in message


def test_the_key_of_a_server_is_read_and_checked(server):
    found = ssh_tunnel.read_host_key("127.0.0.1", server.port)
    assert found.line == server.line and found == ssh_tunnel.host_key(server.line) and found.fingerprint.startswith("SHA256:")
    for wrong in (None, "", "ssh-ed25519", "ssh-ed25519 AAAA", server.line.replace("ecdsa-sha2-nistp256", "ssh-rsa"), server.line + " extra"):
        assert ssh_tunnel.host_key(wrong) is None
    with pytest.raises(ssh_tunnel.TunnelFailed, match="No SSH server answered"), echo() as other:
        ssh_tunnel.read_host_key("127.0.0.1", other)


def test_what_capture_cannot_do_is_refused_with_the_reason(server, monkeypatch):
    ssh = server.settings()
    assert capture_tunnel.why_not("postgres", ssh, True, {"ssl_mode": "verify-full"}) is None
    assert capture_tunnel.why_not("mysql", ssh, True, {"ssl_mode": "verify-ca"}) is None
    assert "verify-ca" in capture_tunnel.why_not("mariadb", ssh, True, {"ssl_mode": "verify-full"})
    assert "require" in capture_tunnel.why_not("mongodb", ssh, True, {"ssl_mode": "verify-ca"})
    assert "not confirmed" in capture_tunnel.why_not("postgres", {**ssh, "tunnel_host_key": "ssh-rsa nonsense"}, False, {})
    assert "SSH password" in capture_tunnel.why_not("postgres", {**ssh, "tunnel_password": ""}, False, {})
    assert "private key" in capture_tunnel.why_not("postgres", {**ssh, "tunnel_auth_method": "key"}, False, {})
    assert "port" in capture_tunnel.why_not("postgres", {**ssh, "tunnel_port": "99999"}, False, {})
    assert "cannot be read through" in capture_tunnel.why_not("polling", ssh, False, {})
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mongodb")
    assert "add postgres to CAPTURE_FIRST_LOAD" in capture_tunnel.why_not("postgres", ssh, False, {})
    assert capture_tunnel.why_not("postgres", {}, False, {}) is None


def test_a_stored_login_does_not_follow_to_another_server(server):
    before = server.settings()
    same = capture_tunnel.merged(before, {"tunnel_username": "other", "tunnel_port": server.port})
    assert same["tunnel_password"] and same["tunnel_host_key"] and same["tunnel_username"] == "other"
    moved = capture_tunnel.merged(before, {"tunnel_host": "10.0.0.9"})
    assert not {"tunnel_password", "tunnel_host_key"} & set(moved)
    assert capture_tunnel.why_not("postgres", moved, False, {})
    given = capture_tunnel.merged(before, {"tunnel_port": 2222, "tunnel_password": "new", "tunnel_host_key": server.line})
    assert (given["tunnel_password"], given["tunnel_host_key"]) == ("new", server.line)
    assert capture_tunnel.merged(before, {}) == {}


def test_the_connect_service_has_the_same_rules(server):
    kind = connectors.find("source", "sqlserver")
    given = {"host": "db", "port": 1433, "database": "d", "username": "u", "password": "p", "ssh": True, "ssh_host": "bastion", "ssh_username": "ops",
             "ssh_private_key": "k", "ssh_host_key": server.line}
    stored = connect_settings.seal(kind, given)
    assert stored["ssh_private_key"].startswith("sealed:") and stored["ssh_port"] == 22 and "ssh_password" not in stored
    assert capture_tunnel.why_not_connect("sqlserver", stored) is None
    with pytest.raises(connect_settings.Invalid, match="confirm"):
        connect_settings.seal(kind, {**given, "ssh_host_key": "ssh-rsa x"})
    with pytest.raises(connect_settings.Invalid, match="Enter Password again"):
        connect_settings.seal(kind, {"ssh_host": "elsewhere"}, stored)
    named = connect_settings.seal(kind, {**given, "port": None, "instance": "SALES"})
    assert "port of the instance" in capture_tunnel.why_not_connect("sqlserver", named)
    off = connect_settings.seal(kind, {**given, "ssh": False})
    assert not any(key.startswith("ssh_") for key in off)
