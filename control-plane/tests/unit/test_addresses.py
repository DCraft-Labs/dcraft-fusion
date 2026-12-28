"""Addresses that customers type never lead to this installation or its machine."""
import ipaddress
import socket
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest
import requests

from app.utils import addresses
from app.utils.addresses import BlockedAddress


@pytest.fixture(autouse=True)
def rules(monkeypatch):
    for name in ("ALLOWED_INTERNAL_HOSTS", "INTERNAL_NETWORKS", "CATALOG_URI", "S3_ENDPOINT"):
        monkeypatch.setattr(addresses.settings, name, "")
    monkeypatch.delenv("KUBERNETES_SERVICE_HOST", raising=False)
    for name in addresses._PROXIES:
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setattr(addresses, "_links", lambda: [])  # the machine that runs the tests can be in any network
    addresses._addresses_of.cache_clear()
    return monkeypatch


def allow(rules, hosts):
    rules.setattr(addresses.settings, "ALLOWED_INTERNAL_HOSTS", hosts)


@pytest.fixture
def server():
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.server.asked.append(self.path)
            self.send_response(302)
            self.send_header("Location", "/again")
            self.send_header("Content-Length", "0")
            self.end_headers()

        def log_message(self, *_):
            pass

    found = HTTPServer(("127.0.0.1", 0), Handler)
    found.asked = []
    threading.Thread(target=found.serve_forever, daemon=True).start()
    yield found
    found.shutdown()


@pytest.mark.parametrize("ip, blocked", [
    ("127.0.0.1", True), ("::1", True), ("0.0.0.0", True), ("::ffff:127.0.0.1", True), ("169.254.169.254", True),
    ("fe80::1", True), ("64:ff9b::a9fe:a9fe", True), ("2002:7f00:1::", True), ("168.63.129.16", True), ("100.100.100.200", True),
    ("fd00:ec2::254", True), ("224.0.0.1", True), ("10.244.3.4", True), ("10.9.0.7", True),
    ("10.9.0.8", False), ("192.168.1.5", False), ("172.16.0.9", False), ("fd12::1", False), ("52.216.1.1", False)])
def test_blocked(rules, ip, blocked):
    rules.setattr(addresses.settings, "INTERNAL_NETWORKS", "10.244.0.0/16")
    rules.setenv("SEARCH_URL", "http://10.9.0.7:8185")
    if blocked:
        with pytest.raises(BlockedAddress, match="belongs to this installation"):
            addresses.resolve(ip, 80)
    else:
        assert addresses.resolve(ip, 80) == [ip]


@pytest.mark.parametrize("url", ["https://h/x?", "https://h/x#a", "file:///etc/passwd", "gopher://h", "", None, "http://", "http://h:x/", "http://h/ x"])
def test_form(url):
    with pytest.raises(BlockedAddress, match="must look like"):
        addresses.check_url(url)


def test_kubernetes_services_are_ours(rules):
    rules.setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
    rules.setattr(addresses.settings, "CATALOG_URI", "http://fusion-nessie:19120/iceberg/")
    asked = []
    known = {"fusion-nessie": "10.1.1.1", "lake.corp.": "10.1.1.1"}
    rules.setattr(socket, "getaddrinfo", lambda name, *a, **k: asked.append(name) or [(0, 0, 0, "", (known[name], 0))] if name in known else [])
    for host in ("fusion-redis", "redis.prod.svc", "redis.prod.svc.cluster.local", "10.110.4.5"):
        with pytest.raises(BlockedAddress, match="belongs to this installation"):
            addresses.resolve(host, 6379)
    assert addresses.resolve("fusion-nessie", 19120) == ["10.1.1.1"]
    assert addresses.resolve("lake.corp", 80) == ["10.1.1.1"] and "lake.corp." in asked
    rules.setattr(addresses, "_links", lambda: [ipaddress.ip_network("10.1.0.0/20")])
    with pytest.raises(BlockedAddress, match="belongs to this installation"):
        addresses.resolve("lake.corp", 80)  # the network that our containers are in


def test_allowed(rules):
    allow(rules, "lake.corp, 127.0.0.1:9000,[::1]:81")
    rules.setattr(addresses.settings, "S3_ENDPOINT", "http://minio:9000")
    for host, port, want in (("lake.corp", 1, True), ("LAKE.corp", 2, True), ("evil-lake.corp", 1, False), ("127.0.0.1", 9000, True),
                             ("127.0.0.1", 9001, False), ("::1", 81, True), ("minio", 9000, True), ("bucket.minio", 9000, True),
                             ("minio", 9001, False)):
        assert addresses._allowed(host, port) is want, (host, port)


def test_the_name_is_looked_up_once(rules, server):
    """The second answer would lead elsewhere; it is never asked for."""
    allow(rules, "lake.corp")
    answers = [[(0, 0, 0, "", ("127.0.0.1", 0))]]
    real = socket.getaddrinfo
    rules.setattr(socket, "getaddrinfo", lambda name, *a, **k: answers.pop() if name == "lake.corp" else real(name, *a, **k))
    reply = addresses.guard_session(requests.Session()).get(f"http://lake.corp:{server.server_port}/x")
    assert reply.status_code == 302 and server.asked == ["/x"] and not answers


def test_requests_and_boto_are_guarded(rules, server):
    url = f"http://localhost:{server.server_port}"
    client = addresses.aws_client("s3", endpoint_url=url, region_name="us-east-1", aws_access_key_id="k", aws_secret_access_key="s")
    with pytest.raises(BlockedAddress, match="belongs to"):
        addresses.guard_session(requests.Session()).get(url)
    with pytest.raises(Exception, match="belongs to"):
        client.head_bucket(Bucket="b")
    assert server.asked == []


def test_the_operators_proxy_stays_in_use(rules, server):
    rules.setenv("http_proxy", f"http://127.0.0.1:{server.server_port}")
    session = addresses.guard_session(requests.Session())
    assert session.get("http://52.216.1.1/x").status_code == 302 and server.asked == ["http://52.216.1.1/x"]
    with pytest.raises(BlockedAddress, match="belongs to"):
        session.get("http://169.254.169.254/latest")
    assert len(server.asked) == 1


# ---------------------------------------------------------------- databases


@pytest.fixture
def port():
    """A server that accepts and says nothing."""
    with socket.create_server(("127.0.0.1", 0)) as found:
        yield found.getsockname()[1]


def test_every_database_driver_is_guarded(rules, port):
    from app.services.platform import mongo_options
    from app.utils import db_tester, db_tls, ssh_tunnel

    tunnel = {"tunnel_host": "127.0.0.1", "tunnel_port": port, "tunnel_auth_method": "password",
              "tunnel_host_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
    for kind in ("postgres", "mysql", "mongodb"):
        for ssh in (None, tunnel):
            ok, why, _ = db_tester.test_connection(kind, "127.0.0.1", port, "db", "u", "p", ssh_config=ssh)
            assert not ok and "belongs to this installation" in why, (kind, ssh, why)
    with pytest.raises(BlockedAddress):
        db_tls.mysql_connect(False, None, host="localhost", port=port, user="u", password="p")
    with pytest.raises(ssh_tunnel.TunnelFailed, match="belongs to this installation"):
        ssh_tunnel.read_host_key("127.0.0.1", port)
    with pytest.raises(BlockedAddress), mongo_options.client("10.0.0.5", 27017, "db", None, None, {"extra_hosts": f"10.0.0.6, 127.0.0.1:{port}"}):
        pass


def test_a_driver_goes_to_the_address_that_was_checked(rules):
    from app.utils import db_tester
    from app.utils.ssh_tunnel import TunnelEnd

    def look(name, *_, **__):
        if name != "db.corp":
            raise socket.gaierror
        return [(0, 0, 0, "", ("192.0.2.1", 0)), (0, 0, 0, "", ("192.0.2.2", 0))]

    rules.setattr(socket, "getaddrinfo", look)
    assert db_tester.direct_address("db.corp", 5432) == {"host": "db.corp,db.corp", "hostaddr": "192.0.2.1,192.0.2.2", "port": 5432}
    assert db_tester.pg_address("db.corp", TunnelEnd("127.0.0.1"), 4000) == {"host": "db.corp", "hostaddr": "127.0.0.1", "port": 4000}
    with pytest.raises(BlockedAddress):
        db_tester.pg_address("127.0.0.1", "127.0.0.1", 4000)  # typed by a person


def test_dial(rules, port):
    with pytest.raises(BlockedAddress):
        addresses.dial("127.0.0.1", port, 2)
    allow(rules, "127.0.0.1")
    addresses.dial("127.0.0.1", port, 2).close()


@pytest.mark.parametrize("extra, want", [
    ("", []), ("b, c:27018", [("b", 27017), ("c", 27018)]), ("[::1]:5,[::2]", [("[::1]", 5), ("[::2]", 27017)])])
def test_members_of_a_replica_set(extra, want):
    from app.services.platform import mongo_options

    assert mongo_options.members("a", 1, {"extra_hosts": extra}) == [("a", 1), *want]
