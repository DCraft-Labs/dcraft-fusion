"""Addresses that a customer typed, or that a customer's server names, and where they may lead.

Refused: loopback, link-local and metadata addresses, and the services of this installation. Other private
networks are allowed, because lakes and databases on the premises are there (``public_http`` is for calls that
may only go to the internet). The name is looked up once and the connection goes to the address that was
checked, so a name cannot point elsewhere in between.

The operator opens a blocked address with ALLOWED_INTERNAL_HOSTS (host or host:port, separated by commas) and
names more networks of this installation in INTERNAL_NETWORKS. The same rules are in Go
(``platform-go/internal/netguard``, copied to ``cdc-sink-go`` and ``cdc-worker-rust/tunnel``), in Rust
(``cdc-worker-rust/src/netguard.rs``) and in ``transform-worker/addresses.py``: change all of them.
"""
from __future__ import annotations

import ipaddress
import os
import socket
import time
from functools import lru_cache
from typing import Any, Dict, List, Optional, Tuple, Union
from urllib.parse import urlsplit

from app.config import settings
from app.utils.public_http import BlockedAddress

INTERNAL = ("The address belongs to this installation or to the machine it runs on, which is not allowed. "
            "The operator can allow it with ALLOWED_INTERNAL_HOSTS")
NOT_FOUND = "The name in the address could not be found"
FORM = "The address must look like https://host:port/path, without ? and #"

IP = Union[ipaddress.IPv4Address, ipaddress.IPv6Address]
# Never a server somebody runs: this host, metadata services outside the link-local range (Azure, Alibaba,
# Oracle, AWS and Google over IPv6), reserved addresses, and IPv6 ranges that hide an IPv4 address.
_NEVER = [ipaddress.ip_network(n) for n in (
    "0.0.0.0/8", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.0/24", "240.0.0.0/4", "fd00:ec2::/32",
    "fd20:ce::254/128", "64:ff9b:1::/48", "2002::/16", "2001::/32")]
_NAT64 = ipaddress.ip_network("64:ff9b::/96")
_PORTS = {"http": 80, "https": 443}
_PROXIES = ("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy")


def check_url(url: Any) -> str:
    """The form of an http(s) address, and an IP address in it. ``resolve`` does the rest when connecting."""
    text = str(url or "").strip()
    found = _split(text)
    if found is None or any(c in text for c in "?#\\") or any(c.isspace() for c in text):
        raise BlockedAddress(FORM)
    check_literal(*found)
    return text


def check_literal(host: str, port: int) -> bool:
    """Whether this is an IP address, without looking anything up. A forbidden one is refused."""
    try:
        ip = ipaddress.ip_address(host.split("%", 1)[0])
    except ValueError:
        return False
    if not _allowed(host, port) and _blocked(ip):
        raise BlockedAddress(INTERNAL)
    return True


def resolve(host: str, port: int) -> List[str]:
    """The addresses of a host that may be connected to. One bad address refuses them all."""
    host = host.strip("[]").rstrip(".").lower()
    if check_literal(host, port):
        return [host]
    opened, name = _allowed(host, port), host
    if not opened and os.environ.get("KUBERNETES_SERVICE_HOST"):
        if "." not in host or ".svc." in host + ".":
            raise BlockedAddress(INTERNAL)
        name = host + "."  # whole names only: the cluster would find "redis.prod" by itself
    try:
        found = list(dict.fromkeys(e[4][0] for e in socket.getaddrinfo(name, port, type=socket.SOCK_STREAM)))
    except (OSError, UnicodeError):
        found = []
    if not found:
        raise BlockedAddress(NOT_FOUND)
    if not opened and any(_blocked(ipaddress.ip_address(a.split("%", 1)[0])) for a in found):
        raise BlockedAddress(INTERNAL)
    return found


def refuse_internal(host: str, port: int) -> None:
    """For a driver that looks names up itself. A name that is not found is left to it, for its own message."""
    try:
        resolve(host, port)
    except BlockedAddress as exc:
        if str(exc) != NOT_FOUND:
            raise


def dial(host: str, port: int, timeout: float) -> socket.socket:
    """A connection to the address that was checked. The next one is tried when the first does not answer."""
    failed: Optional[OSError] = None
    for address in resolve(host, port):
        try:
            made = socket.create_connection((address, port), timeout=timeout)
        except OSError as exc:
            failed = failed or exc
            continue
        made.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        made.setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
        return made
    raise failed or OSError(NOT_FOUND)


def same_server(a: Any, b: Any) -> bool:
    x, y = _split(str(a or "")), _split(str(b or ""))
    return x is not None and x == y


def own_lake(url: Any) -> bool:
    """The catalog of this installation, which every customer may use."""
    return same_server(url, settings.CATALOG_URI)


def _split(url: str) -> Optional[Tuple[str, int]]:
    try:
        at = urlsplit(url)
        port = at.port
    except ValueError:
        return None
    if at.scheme not in _PORTS or not at.hostname:
        return None
    return at.hostname.rstrip("."), port or _PORTS[at.scheme]


def _allowed(host: str, port: int) -> bool:
    entries = [e.strip().lower() for e in settings.ALLOWED_INTERNAL_HOSTS.split(",") if e.strip()]
    entries += [f"[{at[0]}]:{at[1]}" for u in (settings.CATALOG_URI, settings.S3_ENDPOINT) if (at := _split(u))]
    return any(_matches(e, host.lower(), port) for e in entries)


def _matches(entry: str, host: str, port: int) -> bool:
    """Also takes the names below a host: a bucket can be part of the name of its storage."""
    name, colon, number = entry.rpartition(":")
    if colon and number.isdigit() and (name.startswith("[") or ":" not in name):
        if int(number) != port:
            return False
        entry = name
    entry = entry.strip("[]")
    return bool(entry) and (host == entry or host.endswith("." + entry))


def _blocked(ip: IP) -> bool:
    if ip.version == 6:
        if ip.ipv4_mapped:
            ip = ip.ipv4_mapped
        elif ip in _NAT64:
            ip = ipaddress.IPv4Address(int(ip) & 0xFFFFFFFF)
    if ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_unspecified:
        return True
    return any(ip in n for n in _NEVER) or any(ip in n for n in _own_networks()) or (ip.is_private and ip in _own_services())


def _own_networks() -> List[Any]:
    """Those that only this installation's containers are in, as far as we can see that from inside."""
    out = []
    for text in settings.INTERNAL_NETWORKS.split(","):
        try:
            out.append(ipaddress.ip_network(text.strip(), strict=False))
        except ValueError:
            continue
    try:
        api = ipaddress.ip_address(os.environ.get("KUBERNETES_SERVICE_HOST", ""))
    except ValueError:
        return out + (_links() if any(map(os.path.exists, ("/.dockerenv", "/run/.containerenv"))) else [])
    # The first address of the range that services get theirs from. kubeadm's range is larger than usual.
    bits = 108 if api.version == 6 else 12 if str(api) == "10.96.0.1" else 16
    return out + [ipaddress.ip_network(f"{api}/{bits}", strict=False)] + _links()


@lru_cache(maxsize=1)
def _links() -> List[Any]:
    """The networks that this container is attached to."""
    out = []
    try:
        with open("/proc/net/route", encoding="ascii") as routes:
            for row in list(routes)[1:]:
                _, to, gateway, _, _, _, _, mask, *_ = row.split()
                if int(gateway, 16) == 0 and int(mask, 16) != 0:
                    address, bits = (ipaddress.ip_address(int(v, 16).to_bytes(4, "little")) for v in (to, mask))
                    out.append(ipaddress.ip_network(f"{address}/{bits}", strict=False))
    except (OSError, ValueError):
        pass
    return out


def _own_services() -> List[IP]:
    """The hosts in our own settings: every *_URL, and what Kubernetes tells about its services."""
    names = set()
    for name, value in {**settings.model_dump(), **os.environ}.items():
        if name.endswith("_SERVICE_HOST"):
            names.add(str(value))
        elif name.endswith("_URL") and "://" in str(value or ""):
            try:
                names.add(urlsplit(str(value)).hostname or "")
            except ValueError:
                continue
    minute = int(time.monotonic() // 60)
    return [ip for name in names if name for ip in _addresses_of(name, minute)]


@lru_cache(maxsize=256)
def _addresses_of(name: str, _minute: int) -> Tuple[IP, ...]:
    try:
        return tuple({ipaddress.ip_address(e[4][0].split("%", 1)[0]) for e in socket.getaddrinfo(name, None)})
    except (OSError, ValueError):
        return ()  # not found: it cannot be told apart, but the networks are checked as well


# ---------------------------------------------------------------- HTTP clients


def _is_proxy(host: str, port: int) -> bool:
    return any(_split(os.environ.get(name, "")) == (host, port) for name in _PROXIES)


@lru_cache(maxsize=None)
def _checked(pool: type) -> type:
    """A urllib3 connection pool that looks names up here. Certificates are still checked against the name."""
    if pool.__name__.startswith("Checked"):
        return pool

    class Connection(pool.ConnectionCls):  # type: ignore[name-defined]
        def _new_conn(self) -> Any:
            name, failed = self._dns_host, None
            if _is_proxy(name, self.port):  # the operator's own; ``guard_*`` checked the target
                return super()._new_conn()
            try:
                for address in resolve(name, self.port):
                    self._dns_host = address
                    try:
                        return super()._new_conn()
                    except Exception as exc:  # the next address may answer
                        failed = failed or exc
            finally:
                self._dns_host = name
            raise failed  # type: ignore[misc]

    return type("Checked" + pool.__name__, (pool,), {"ConnectionCls": Connection})


def _guard_pools(manager: Any) -> Any:
    manager.pool_classes_by_scheme = {k: _checked(v) for k, v in manager.pool_classes_by_scheme.items()}
    return manager


def _check_target(url: str) -> None:
    found = _split(url)
    if found is None:
        raise BlockedAddress(FORM)
    resolve(*found)


def guard_session(session: Any) -> Any:
    """For a ``requests`` session: every connection is checked and no redirect is followed. Call it again after
    another adapter was mounted."""
    for adapter in session.adapters.values():
        _guard_adapter(adapter)
    session.get_redirect_target = lambda _: None
    return session


def _guard_adapter(adapter: Any) -> None:
    from requests.utils import select_proxy

    if getattr(adapter, "checks_addresses", False):
        return
    adapter.checks_addresses = True
    send, manager_for = adapter.send, adapter.proxy_manager_for
    _guard_pools(adapter.poolmanager)

    def checked_send(request: Any, *args: Any, **kw: Any) -> Any:
        if select_proxy(request.url, kw.get("proxies")):
            _check_target(request.url)
        return send(request, *args, **kw)

    adapter.send = checked_send
    adapter.proxy_manager_for = lambda *args, **kw: _guard_pools(manager_for(*args, **kw))


def guard_aws(client: Any) -> Any:
    """For a boto3 client: every connection is checked. boto3 follows no redirect to another address of a server."""
    http = client._endpoint.http_session
    managers = http._get_connection_manager

    def checked(url: str, proxy_url: Optional[str] = None) -> Any:
        if proxy_url:
            _check_target(url)
        return _guard_pools(managers(url, proxy_url))

    http._get_connection_manager = checked
    return client


def aws_client(service: str, **options: Any) -> Any:
    import boto3
    from botocore.config import Config

    kept: Dict[str, Any] = {k: v for k, v in options.items() if v is not None}
    kept.setdefault("config", Config(connect_timeout=10, read_timeout=30, retries={"total_max_attempts": 2}))
    return guard_aws(boto3.client(service, **kept))
