"""The databases that a customer names are checked before anything is sent to them."""
import logging
import socket
import types

import httpx
import pytest

import addresses
import iceberg_writer
import postgres_events as events


@pytest.fixture(autouse=True)
def closed(monkeypatch):
    for name in ("ALLOWED_INTERNAL_HOSTS", "INTERNAL_NETWORKS", "KUBERNETES_SERVICE_HOST"):
        monkeypatch.delenv(name, raising=False)


def names(monkeypatch, **known):
    def look(name, port, *_, **__):
        if name.replace(".", "_") not in known:
            raise socket.gaierror
        return [(2, 1, 6, "", (a, port or 0)) for a in known[name.replace(".", "_")]]
    monkeypatch.setattr(addresses.socket, "getaddrinfo", look)


@pytest.mark.parametrize("host", ["127.0.0.1", "::1", "[::1]", "169.254.169.254", "0.0.0.0", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "fd00:ec2::254"])
def test_never(host):
    with pytest.raises(addresses.Blocked, match="ALLOWED_INTERNAL_HOSTS"):
        addresses.resolve(host, 5432)


def test_names(monkeypatch):
    names(monkeypatch, db_example_com=["203.0.113.9", "10.1.2.3"], mixed_example_com=["203.0.113.9", "127.0.0.1"], redis=["10.9.9.9"])
    assert addresses.postgres("db.example.com", None) == {"host": "db.example.com,db.example.com", "hostaddr": "203.0.113.9,10.1.2.3", "port": 5432}
    with pytest.raises(addresses.Blocked):
        addresses.resolve("mixed.example.com", 5432)
    with pytest.raises(addresses.Blocked, match="could not be found"):
        addresses.resolve("gone.example.com", 5432)
    monkeypatch.setenv("REDIS_URL", "redis://redis:6379/0")
    with pytest.raises(addresses.Blocked):
        addresses.resolve("10.9.9.9", 6379)


def test_opened_by_the_operator(monkeypatch):
    monkeypatch.setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1:5432")
    assert addresses.resolve("127.0.0.1", 5432) == ["127.0.0.1"]
    with pytest.raises(addresses.Blocked):
        addresses.resolve("127.0.0.1", 5433)


def test_in_a_cluster_short_names_are_refused(monkeypatch):
    names(monkeypatch, postgres=["10.96.7.7"], pg_other_svc_cluster_local=["10.96.7.8"])
    monkeypatch.setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
    for host in ("postgres", "pg.other.svc.cluster.local", "10.96.7.7"):
        with pytest.raises(addresses.Blocked, match="ALLOWED_INTERNAL_HOSTS"):
            addresses.resolve(host, 5432)


@pytest.mark.parametrize("call", [
    lambda: events.connect_args({"host": "127.0.0.1", "port": 5432, "database": "d", "username": "u"}),
    *[lambda kind=kind: iceberg_writer._get_source_schema({"connector_type": kind, "host": "127.0.0.1", "database_name": "d", "username": "u",
                                                           "password": "p"}, "s", "t") for kind in ("postgres", "mysql", "mongodb")],
])
def test_every_way_out_is_checked(call):
    with pytest.raises(addresses.Blocked):
        call()


class Gone:
    """A control plane that no longer knows the connection, or that has trouble."""

    def __init__(self, code):
        self.code, self.told = code, []

    def get(self, path):
        request = httpx.Request("GET", "http://control-plane" + path)
        raise httpx.HTTPStatusError("no", request=request, response=httpx.Response(self.code, request=request))

    def ask(self, path, params=None):
        return self.get(path)

    def post(self, path, body):
        self.told.append((path, body))
        return {}


@pytest.mark.parametrize("code, alerts", [(404, 0), (503, 1)])
def test_a_removed_connection_is_no_alarm(code, alerts, caplog):
    plane = Gone(code)
    redis = types.SimpleNamespace(eval=lambda *_: 0)  # only asked to give the turn back
    work = events.Delivery("c", redis, plane, None, None)
    with caplog.at_level(logging.WARNING):
        for _ in range(5):
            work.run(lambda: False)
    assert len([p for p, _ in plane.told if p.endswith("/alerts")]) == alerts, plane.told
    assert (work.failures == 0) == (code == 404)
    assert ("was removed" in caplog.text) == (code == 404)
    if alerts:
        assert "503" in str(plane.told) and "HTTPStatusError" not in str(plane.told)
