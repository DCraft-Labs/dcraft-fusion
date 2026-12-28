"""Settings of sources and destinations of the ``connect`` service: checked, and secrets encrypted."""
from __future__ import annotations

from typing import Any, Dict, Optional

import httpx

from app.config import settings
from app.connectors import Connector
from app.utils import ssh_tunnel
from app.utils.crypto import decrypt_secret, encrypt_secret

SEALED = "sealed:"
# Where the settings are kept inside sources.config and destinations.connection_config. A row
# without it belongs to another worker, for example a Snowflake login that only reads history.
KEY = "connect"
HIDDEN = "********"


class Invalid(ValueError):
    """The settings are not usable. The text is meant for the person who entered them."""


class Unavailable(RuntimeError):
    """The connect service did not answer."""


def _shown(field, values: Dict[str, Any]) -> bool:
    return all(values.get(k) == v for k, v in (field.show_if or {}).items())


def choices(field) -> Optional[list]:
    """What a person may choose here. Every sign-in as the service itself ends with the same words."""
    if not field.choices or settings.CONNECT_OWN_IDENTITY:
        return field.choices
    return [c for c in field.choices if not c.endswith(" of this service")]


def offered(connector: Connector) -> Connector:
    return connector.model_copy(update={"fields": [f.model_copy(update={"choices": choices(f)}) for f in connector.fields if not f.managed]})


def seal(connector: Connector, given: Dict[str, Any], before: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    """What to store. Fields that do not apply (``show_if``) are dropped.

    A secret that is left out or still hidden keeps its old value; null removes it.
    """
    unknown = set(given) - {f.key for f in connector.fields}
    if unknown:
        raise Invalid(f"unknown settings: {', '.join(sorted(unknown))}")
    before = before or {}
    plain = {f.key: given.get(f.key, before.get(f.key, f.default)) for f in connector.fields}
    # Otherwise somebody could point a saved login at a server of their own and read it there. The same
    # happens on the way to the right server when its certificate is no longer checked.
    was = {f.key: before.get(f.key, f.default) for f in connector.fields}
    moved = bool(before) and any((f.address or f.guards) and (plain[f.key] if _shown(f, plain) else None) != (was[f.key] if _shown(f, was) else None)
                                 for f in connector.fields)
    out: Dict[str, Any] = {}
    for f in connector.fields:
        if not _shown(f, plain):
            continue
        value = plain[f.key]
        removed = f.key in given and given[f.key] is None
        if f.secret and not removed and (value in (None, "", HIDDEN) or value == before.get(f.key)):
            value = before.get(f.key)
            if value and moved:
                raise Invalid(f"The address, or how it is checked, changed. Enter {f.label} again")
        if value in (None, ""):
            if f.required:
                raise Invalid(f"{f.label} is missing")
            continue
        if f.choices and value not in f.choices:
            raise Invalid(f"{f.label} must be one of: {', '.join(f.choices)}")
        if f.kind == "choice" and value not in choices(f):
            raise Invalid(f"{f.label}: '{value}' is switched off on this installation")
        if f.kind == "number" and (isinstance(value, bool) or not isinstance(value, (int, float))):
            raise Invalid(f"{f.label} must be a number")
        if f.kind == "host_key" and ssh_tunnel.host_key(value) is None:
            raise Invalid(f"{f.label}: read the key of the server and confirm it")
        if f.kind == "switch" and not isinstance(value, bool):
            raise Invalid(f"{f.label} must be on or off")
        if f.secret:
            value = str(value)
            # Only a value that was stored before may already be encrypted.
            if value != before.get(f.key):
                value = SEALED + encrypt_secret(value)
        out[f.key] = value
    return out


def unseal(stored: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """For the connect service only. Never log or return it to a person."""
    return {k: decrypt_secret(v[len(SEALED):]) if isinstance(v, str) and v.startswith(SEALED) else v
            for k, v in (stored or {}).items()}


def of(config: Any) -> Optional[Dict[str, Any]]:
    """The stored settings of a row, or None when the connect service does not handle it."""
    found = config.get(KEY) if isinstance(config, dict) else None
    return found if isinstance(found, dict) else None


def hide(stored: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    return {k: HIDDEN if isinstance(v, str) and v.startswith(SEALED) else v for k, v in (stored or {}).items()}


def _ask(path: str, connector: Connector, plain: Dict[str, Any]) -> Dict[str, Any]:
    return ask(path, {"category": connector.category, "connector_type": connector.connector_type, "settings": plain})


def ask(path: str, body: Dict[str, Any]) -> Dict[str, Any]:
    """One question to the connect service."""
    try:
        answer = httpx.post(f"{settings.CONNECT_URL.rstrip('/')}{path}", json=body, timeout=65.0,
                            headers={"X-Worker-Token": settings.WORKER_SHARED_SECRET})
        out = answer.json()
    except (httpx.HTTPError, ValueError) as exc:
        raise Unavailable("The connect service did not answer. Check that it is running.") from exc
    if answer.status_code == 422:
        raise Invalid(str(out.get("error") or "the system refused the connection"))
    if answer.status_code != 200:
        raise Unavailable(f"The connect service answered with status {answer.status_code}.")
    return out


def check(connector: Connector, plain: Dict[str, Any]) -> int:
    """Milliseconds the check took. Raises Invalid with the reason when it failed."""
    return int(_ask("/v1/check", connector, plain).get("latency_ms") or 0)


def discover(connector: Connector, plain: Dict[str, Any]) -> Dict[str, Any]:
    """Tables in the shape that ``sources.discovery_cache`` has for databases."""
    schemas: Dict[str, list] = {}
    for t in _ask("/v1/discover", connector, plain).get("tables") or []:
        keys = t.get("keys") or []
        schemas.setdefault(t.get("schema") or "", []).append({
            "table_name": t["name"], "schema_name": t.get("schema") or "", "table_type": "TABLE", "row_count": t.get("rows"), "primary_keys": keys,
            "columns": [{"column_name": c["name"], "data_type": c["type"], "is_nullable": bool(c.get("nullable")),
                         "is_primary_key": c["name"] in keys} for c in t.get("columns") or []],
        })
    return {"schemas": [{"schema_name": name, "tables": tables} for name, tables in schemas.items()]}
