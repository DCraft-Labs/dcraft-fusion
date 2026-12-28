"""HTTP calls to addresses that a user typed in.

Such an address must never reach a machine inside our network. The name is resolved once,
every address it has must be public, and the call goes to the address that was checked, so
that a name cannot point elsewhere between the check and the call. Redirects are not followed.
"""
from __future__ import annotations

import ipaddress
import socket
from typing import Any, Mapping, Optional

import httpx

from app.config import settings

MAX_REPLY_BYTES = 2048
# These public ranges carry an IPv4 address that may be a private one.
_TRANSLATED = [ipaddress.ip_network(n) for n in ("64:ff9b::/96", "64:ff9b:1::/48", "2002::/16", "2001::/32")]


class BlockedAddress(ValueError):
    """The address is not allowed. The text can be shown to the user."""


def _allowed_hosts() -> set[str]:
    return {h.strip().lower() for h in settings.ALERT_ALLOWED_INTERNAL_HOSTS.split(",") if h.strip()}


def is_public(address: str) -> bool:
    ip = ipaddress.ip_address(address.split("%", 1)[0])
    if ip.version == 6 and any(ip in net for net in _TRANSLATED):
        return False
    return ip.is_global and not (ip.is_multicast or ip.is_reserved or ip.is_unspecified or ip.is_loopback)


def parse(url: str) -> httpx.URL:
    """The address, if its form is acceptable. Does not look the name up."""
    try:
        parsed = httpx.URL((url or "").strip())
        port = parsed.port
    except (httpx.InvalidURL, ValueError):
        raise BlockedAddress("This is not a valid web address.")
    if parsed.scheme != "https" or not parsed.host:
        raise BlockedAddress("The address must start with https://.")
    if parsed.userinfo:
        raise BlockedAddress("The address must not contain a user name or password.")
    if port is not None and not 1 <= port <= 65535:
        raise BlockedAddress("The port is not valid.")
    if parsed.host.lower() in _allowed_hosts():
        return parsed
    try:
        literal = is_public(parsed.host)
    except ValueError:
        return parsed
    if not literal:
        raise BlockedAddress("The address points inside a private network, which is not allowed.")
    return parsed


def resolve(url: str) -> tuple[httpx.URL, str]:
    """The address and the one IP to connect to."""
    parsed = parse(url)
    try:
        found = socket.getaddrinfo(parsed.host, parsed.port or 443, type=socket.SOCK_STREAM)
    except (OSError, UnicodeError):
        raise BlockedAddress(f"The name {parsed.host} could not be found.")
    addresses = [entry[4][0] for entry in found]
    if not addresses:
        raise BlockedAddress(f"The name {parsed.host} could not be found.")
    if parsed.host.lower() not in _allowed_hosts() and not all(is_public(a) for a in addresses):
        raise BlockedAddress("The address points inside a private network, which is not allowed.")
    return parsed, addresses[0]


def send_json(url: str, body: Mapping[str, Any], method: str = "POST", timeout: float = 10.0,
              headers: Optional[Mapping[str, str]] = None) -> tuple[int, str]:
    """Send a JSON body. Returns the status and the start of the reply."""
    parsed, address = resolve(url)
    host = parsed.host if parsed.port in (None, 443) else f"{parsed.host}:{parsed.port}"
    with httpx.Client(follow_redirects=False, trust_env=False, timeout=timeout) as client:
        with client.stream(method, parsed.copy_with(host=address), json=dict(body),
                           headers={**(headers or {}), "Host": host, "User-Agent": "fusion-alerts"},
                           extensions={"sni_hostname": parsed.host}) as reply:
            text = b""
            for part in reply.iter_bytes():
                text += part
                if len(text) >= MAX_REPLY_BYTES:
                    break
            return reply.status_code, text[:MAX_REPLY_BYTES].decode("utf-8", "replace")
