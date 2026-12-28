"""How a MongoDB source is reached. The capture worker (cdc-worker-rust/src/mongo_login.rs) builds
the same from ``for_worker``, so what the connection test finds is what capture will find."""
from __future__ import annotations

import os
import re
import tempfile
from contextlib import contextmanager
from typing import Any, Dict, Iterator, List, Optional, Tuple
from urllib.parse import parse_qsl, quote

from app.utils import addresses, db_tls

READ_PREFERENCES = ("primary", "primaryPreferred", "secondary", "secondaryPreferred", "nearest")
# Known to both drivers, and with a meaning for a reader.
PARAMS = ("appName", "authMechanism", "authMechanismProperties", "connectTimeoutMS", "directConnection", "heartbeatFrequencyMS",
          "localThresholdMS", "maxIdleTimeMS", "maxPoolSize", "maxStalenessSeconds", "minPoolSize", "readPreferenceTags",
          "retryReads", "serverSelectionTimeoutMS")
_KNOWN = {name.lower() for name in PARAMS}
_OWN_FIELD = {"authsource": "Auth source", "replicaset": "Replica set name", "readpreference": "Read preference",
              "tls": "SSL / TLS", "ssl": "SSL / TLS"}
_MEMBER = re.compile(r"(?:[A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(?::\d{1,5})?")


def for_worker(config: Optional[Dict[str, Any]]) -> Dict[str, str]:
    given = config or {}

    def text(*keys: str) -> str:
        return next((str(given[k]).strip() for k in keys if given.get(k)), "")

    # Sources from before why_not existed can have parameters that capture never used.
    params = text("extra_uri_params").strip("?&").split("&")
    members = [m.strip() for m in text("extra_hosts").split(",") if m.strip()]
    return {
        "auth_source": text("auth_source", "authSource") or "admin",
        "replica_set": text("replica_set", "replicaSet"),
        "extra_hosts": ",".join(members),
        "read_preference": text("read_preference", "readPreference"),
        "uri_params": "&".join(part for part in params if part.partition("=")[0].lower() in _KNOWN),
    }


def why_not(config: Optional[Dict[str, Any]], through_tunnel: bool) -> Optional[str]:
    """Why these options cannot be used, or None."""
    o = for_worker(config)
    if o["read_preference"] and o["read_preference"] not in READ_PREFERENCES:
        return f"Read preference must be one of: {', '.join(READ_PREFERENCES)}"
    for member in o["extra_hosts"].split(",") if o["extra_hosts"] else []:
        if not _MEMBER.fullmatch(member):
            return f"'{member}' is not a member of a replica set. Enter a host and a port"
    names = set()
    params = str((config or {}).get("extra_uri_params") or "").strip().strip("?&")
    for part in params.split("&") if params else []:
        name, sign, value = part.partition("=")
        if not sign or not name or not value or re.search(r"[\s/?#@]", part):
            return "Write the URI parameters as name=value, with & between them"
        if name.lower() in _OWN_FIELD:
            return f"{name} has a field of its own: {_OWN_FIELD[name.lower()]}"
        if name.lower() not in _KNOWN:
            return f"Capture cannot use the URI parameter {name}. It knows: {', '.join(PARAMS)}"
        names.add(name.lower())
    if through_tunnel and o["extra_hosts"]:
        return "An SSH tunnel leads to one server, so more members cannot be used with it"
    if through_tunnel and "directconnection" in names:
        return "With an SSH tunnel directConnection is always on. Leave it out"
    if "directconnection" in names and o["extra_hosts"]:
        return "directConnection is for one server. Take it out, or take the other members out"
    if "maxstalenessseconds" in names and o["read_preference"] in ("", "primary"):
        return "maxStalenessSeconds needs a read preference other than primary"
    if "readpreferencetags" in names and o["read_preference"] in ("", "primary"):
        return "readPreferenceTags needs a read preference other than primary"
    return None


def members(host: str, port: int, config: Optional[Dict[str, Any]]) -> List[Tuple[str, int]]:
    """Every server that the settings name."""
    out = [(host, port)]
    for member in filter(None, for_worker(config)["extra_hosts"].split(",")):
        name, colon, number = member.rpartition(":")
        out.append((name, int(number)) if colon and number.isdigit() else (member, 27017))  # _MEMBER: IPv6 is in brackets
    return out


def uri(host: str, port: int, database: str, username: Optional[str], password: Optional[str], config: Optional[Dict[str, Any]], through_tunnel: bool = False) -> str:
    o = for_worker(config)

    def enc(text: Optional[str]) -> str:
        return quote(text or "", safe="")

    login = f"{enc(username)}:{enc(password)}@" if username else ""
    hosts = f"{host}:{port}" + (f",{o['extra_hosts']}" if o["extra_hosts"] and not through_tunnel else "")
    options: List[str] = ["directConnection=true"] if through_tunnel else []
    if login:
        options.append(f"authSource={enc(o['auth_source'])}")
    if o["replica_set"]:
        options.append(f"replicaSet={enc(o['replica_set'])}")
    if o["read_preference"]:
        options.append(f"readPreference={enc(o['read_preference'])}")
    if o["uri_params"]:
        options.append(o["uri_params"])
    return f"mongodb://{login}{hosts}/{enc(database)}?{'&'.join(options)}"


@contextmanager
def client(host: str, port: int, database: str, username: Optional[str], password: Optional[str], config: Optional[Dict[str, Any]],
           through_tunnel: bool = False, ssl_enabled: bool = False, ssl_config: Optional[Dict[str, Any]] = None) -> Iterator[Any]:
    from pymongo import MongoClient

    given = {name.lower() for name, _ in parse_qsl(for_worker(config)["uri_params"])}
    options: Dict[str, Any] = {} if "serverselectiontimeoutms" in given else {"serverSelectionTimeoutMS": 10_000}
    if not through_tunnel:
        for member in members(host, port, config):
            addresses.refuse_internal(*member)
    files: List[str] = []
    try:
        if ssl_enabled:
            options.update(_tls(ssl_config or {}, files))
        opened = MongoClient(uri(host, port, database, username, password, config, through_tunnel), **options)
        try:
            yield opened
        finally:
            opened.close()
    finally:
        for path in files:
            os.unlink(path)


def _tls(ssl: Dict[str, Any], files: List[str]) -> Dict[str, Any]:
    """As the worker does it: verify-ca is as strict as verify-full, and "TLS if possible" is TLS."""
    mode = db_tls.mode_of(True, ssl)
    if mode == "disable":
        return {}

    def file(*texts: str) -> str:
        with tempfile.NamedTemporaryFile("w", suffix=".pem", delete=False) as out:  # only this user can read it
            files.append(out.name)
            out.write("\n".join(texts))
        return out.name

    out: Dict[str, Any] = {"tls": True, "tlsAllowInvalidCertificates": mode not in ("verify-ca", "verify-full")}
    if ssl.get("ssl_ca"):
        out["tlsCAFile"] = file(ssl["ssl_ca"])
    if ssl.get("ssl_cert") and ssl.get("ssl_key"):
        out["tlsCertificateKeyFile"] = file(ssl["ssl_cert"], ssl["ssl_key"])
    return out
