"""Which lake catalog a destination means. Two destinations can describe the same one in different words."""
from __future__ import annotations

import base64
import binascii
import ipaddress
import re
import time
from concurrent.futures import ThreadPoolExecutor, TimeoutError as TooSlow
from typing import Any, Dict, FrozenSet, Optional, Tuple
from urllib.parse import urlsplit

from app.models.source_destination import Destination
from app.services.platform.upkeep_destinations import settings_from
from app.utils import addresses

# kind, host, port, and what tells the catalogs of one server apart. No host: the cloud provider keeps the catalog.
Place = Tuple[str, str, int, str]
_PORTS = {"http": 80, "https": 443, "postgres": 5432, "mysql": 3306}
_NESSIE = re.compile(r"(.*)/iceberg(?:/([^/|]+))?(?:\|.*)?")
_NAMES_KEPT = 300.0  # seconds
_WAIT = 2.0  # somebody is waiting for the answer; a name that takes longer counts as not known
_lookups = ThreadPoolExecutor(4, thread_name_prefix="lake-names")
_known: Dict[Tuple[str, int], Tuple[float, FrozenSet[str]]] = {}


def of(dest: Destination) -> Optional[Place]:
    """None when the writers could not open it either."""
    return of_config(dest.connection_config or {})


def of_config(cfg: Dict[str, Any]) -> Optional[Place]:
    try:
        s = settings_from(cfg)
        return _place(s, cfg)
    except Exception:  # its text could hold what a person typed
        return None


def _place(s: Dict[str, Any], cfg: Dict[str, Any]) -> Place:
    kind, warehouse = s["catalog"], s["warehouse"].strip("/").lower()
    if kind == "glue":
        if cfg.get("glue_endpoint"):
            host, port, path = _server(cfg["glue_endpoint"])
            return "glue", host, port, path
        account = str(cfg.get("glue_account_id") or "") or _account(s["aws"])
        return "glue", "", 0, f"{account} {s['properties'].get('glue.region') or ''}".lower()
    if kind == "biglake" or warehouse.startswith("arn:"):  # AWS's own REST address for S3 Tables takes the ARN too
        return "biglake" if kind == "biglake" else "s3tables", "", 0, warehouse
    host, port, path = _server(s["uri"])
    if kind == "sql":
        family = "postgres" if s["uri"].startswith("postgres") else "mysql"
        return family, host, port or _PORTS[family], f"{path} {s['name']}"
    region = re.fullmatch(r"glue\.([a-z0-9-]+)\.(?:api\.aws|amazonaws\.com(?:\.cn)?)", host)
    if region:
        return "glue", "", 0, f"{warehouse.split(':')[0] or _account(s['aws'])} {region[1]}"
    if kind == "nessie":  # its warehouses share one list of tables
        root, ref = _NESSIE.fullmatch(path).groups()
        return "nessie", host, port, f"{root} {ref or 'main'}"
    return "rest", host, port, f"{path} {warehouse}"


def _server(url: str) -> Tuple[str, int, str]:
    at = urlsplit(url)
    return (at.hostname or "").rstrip("."), at.port or _PORTS.get(at.scheme, 0), at.path.rstrip("/")


def _account(aws: Dict[str, Any]) -> str:
    """The AWS account of a role or an access key; the key itself when it does not tell."""
    arn = str(aws.get("role_arn") or "").split(":")
    if len(arn) > 4 and arn[4]:
        return arn[4]
    key = str(aws.get("access_key_id") or "")
    try:  # AWS writes the account into the key's name
        number = int.from_bytes(base64.b32decode(key[4:])[:6], "big") if len(key) == 20 else 0
    except (binascii.Error, ValueError):
        number = 0
    return str((number & 0x7FFFFFFFFF80) >> 7).zfill(12) if number else key


def same(a: Optional[Place], b: Optional[Place]) -> bool:
    """Whether both lead to one catalog, as far as that can be known without asking it."""
    if a is None or b is None:
        return False
    if {a[0], b[0]} == {"nessie", "rest"}:
        a, b = _as_nessie(a), _as_nessie(b)
        if a is None or b is None:
            return False
    if (a[0], a[2:]) != (b[0], b[2:]):
        return False
    return a[1] == b[1] or bool(_private(a[1], a[2]) & _private(b[1], b[2]))


def _as_nessie(p: Place) -> Optional[Place]:
    """A Nessie server can be entered as an Iceberg REST catalog too."""
    if p[0] == "nessie":
        return p
    found = _NESSIE.fullmatch(p[3].partition(" ")[0])
    return ("nessie", p[1], p[2], f"{found[1]} {found[2] or 'main'}") if found else None


def _private(host: str, port: int) -> FrozenSet[str]:
    """The addresses behind a name, only those in private networks: many customers of a cloud service share the public ones."""
    if not host:
        return frozenset()
    at, found = _known.get((host, port), (0.0, frozenset()))
    if at < time.monotonic() - _NAMES_KEPT or not at:
        try:
            found = frozenset(a for a in _lookups.submit(addresses.resolve, host, port).result(_WAIT) if ipaddress.ip_address(a.split("%", 1)[0]).is_private)
        except (addresses.BlockedAddress, TooSlow):
            found = frozenset()
        if len(_known) > 5000:
            _known.clear()
        _known[(host, port)] = (time.monotonic(), found)
    return found
