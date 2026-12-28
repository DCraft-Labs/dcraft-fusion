"""Where a database that a customer typed may be: not in this installation or on the machine it runs on.
Other private networks are allowed.

The same rules as in control-plane/app/utils/addresses.py, where they are explained, and in
platform-go/internal/netguard: change all of them. ALLOWED_INTERNAL_HOSTS opens an address.
"""
from __future__ import annotations

import ipaddress
import os
import socket
import time
from functools import lru_cache
from typing import Any, Dict, List, Tuple, Union
from urllib.parse import urlsplit

INTERNAL = ("the address belongs to this installation or to the machine it runs on, which is not allowed. "
            "The operator can allow it with ALLOWED_INTERNAL_HOSTS")
NOT_FOUND = "the name in the address could not be found"
IP = Union[ipaddress.IPv4Address, ipaddress.IPv6Address]
_NEVER = [ipaddress.ip_network(n) for n in (
    "0.0.0.0/8", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.0/24", "240.0.0.0/4", "fd00:ec2::/32",
    "fd20:ce::254/128", "64:ff9b:1::/48", "2002::/16", "2001::/32")]
_NAT64 = ipaddress.ip_network("64:ff9b::/96")


class Blocked(RuntimeError):
    """The text can be shown to people."""


def postgres(host: Any, port: Any) -> Dict[str, Any]:
    """Arguments for psycopg2.connect: the addresses that were checked. The certificate has the name of the host."""
    found = resolve(str(host or ""), int(port or 5432))
    return {"host": ",".join([str(host)] * len(found)), "hostaddr": ",".join(found), "port": int(port or 5432)}


def resolve(host: str, port: int) -> List[str]:
    """The addresses of a host that may be connected to. One bad address refuses them all."""
    host = host.strip().strip("[]").rstrip(".").lower()
    opened, name = _allowed(host, port), host
    try:
        ip = ipaddress.ip_address(host.split("%", 1)[0])
    except ValueError:
        ip = None
    if ip is not None:
        if not opened and _blocked(ip):
            raise Blocked(f"{host}:{port}: {INTERNAL}")
        return [host]
    if not opened and os.environ.get("KUBERNETES_SERVICE_HOST"):
        if "." not in host or ".svc." in host + ".":
            raise Blocked(f"{host}:{port}: {INTERNAL}")
        name = host + "."  # whole names only: the cluster would find "redis.prod" by itself
    try:
        found = list(dict.fromkeys(e[4][0] for e in socket.getaddrinfo(name, port, type=socket.SOCK_STREAM))) if host else []
    except (OSError, UnicodeError):
        found = []
    if not found:
        raise Blocked(f"{host}:{port}: {NOT_FOUND}")
    if not opened and any(_blocked(ipaddress.ip_address(a.split("%", 1)[0])) for a in found):
        raise Blocked(f"{host}:{port}: {INTERNAL}")
    return found


def _allowed(host: str, port: int) -> bool:
    return any(_matches(e.strip().lower(), host, port) for e in os.environ.get("ALLOWED_INTERNAL_HOSTS", "").split(","))


def _matches(entry: str, host: str, port: int) -> bool:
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
    for text in os.environ.get("INTERNAL_NETWORKS", "").split(","):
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
    for name, value in os.environ.items():
        if name.endswith("_SERVICE_HOST"):
            names.add(value)
        elif name.endswith("_URL") and "://" in value:
            try:
                names.add(urlsplit(value).hostname or "")
            except ValueError:
                continue
    minute = int(time.monotonic() // 60)
    return [ip for name in names if name for ip in _addresses_of(name, minute)]


@lru_cache(maxsize=256)
def _addresses_of(name: str, _minute: int) -> Tuple[IP, ...]:
    try:
        return tuple({ipaddress.ip_address(e[4][0].split("%", 1)[0]) for e in socket.getaddrinfo(name, None)})
    except (OSError, ValueError):
        return ()
