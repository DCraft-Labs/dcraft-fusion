"""A stored login belongs to the server it was entered for. Whoever changes the server has to enter
it again: otherwise a person who may not know the password could have it sent to a server of their own."""
from __future__ import annotations

import re
from typing import Any, Dict, List, Optional
from urllib.parse import parse_qsl

from fastapi import HTTPException, status

from app.services.platform import mongo_options

HIDDEN = "********"
_ADDRESS = re.compile(r"(^|_)(host|hosts|port|uri|url|endpoint)$")
# Holds the login of its own database, so it cannot be moved without it, and no other secret goes there.
_WITH_ITS_LOGIN = "sql_catalog_uri"
SECRETS = {
    "password": "the password",
    "aws_secret_access_key": "the AWS secret access key",
    "aws_session_token": "the AWS session token",
    "s3_secret_access_key": "the secret access key of the storage",
    "s3_session_token": "the session token of the storage",
    "catalog_credential": "the credential of the catalog",
    "catalog_oauth_token": "the token of the catalog",
    "gcp_credentials_json": "the key file of the Google service account",
}


def given(value: Any) -> bool:
    return value not in (None, "", HIDDEN)


def _plain(value: Any) -> Optional[str]:
    return str(value).strip().rstrip("/") or None if value not in (None, "", False) else None


def _tls(enabled: Any, ssl: Optional[Dict[str, Any]]) -> Any:
    if not enabled:
        return None
    ssl = ssl or {}
    return (ssl.get("ssl_mode") or "require", *(_plain(ssl.get(new) or ssl.get(old)) for new, old in (("ssl_ca", "ca_cert"), ("ssl_cert", "client_cert"))))


def _tunnel(ssh: Optional[Dict[str, Any]]) -> Any:
    ssh = ssh or {}
    if not ssh.get("tunnel_host"):
        return None
    return (_plain(ssh["tunnel_host"]), str(ssh.get("tunnel_port") or 22), _plain(ssh.get("tunnel_username")), _plain(ssh.get("tunnel_host_key")))


def _refuse(names: List[str]) -> None:
    raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY,
                        detail=f"The server, the user or the way to connect changed. Enter {' and '.join(names)} again: what is stored was entered for the old settings.")


def of_source(at: Dict[str, Any]) -> tuple:
    """Where the password of a source goes, and how well that is checked."""
    mongo = mongo_options.for_worker(at.get("config"))
    sign_in = sorted((k.lower(), v) for k, v in parse_qsl(mongo["uri_params"]) if k.lower().startswith("auth"))
    return (_plain(at.get("host")), _plain(at.get("port")), _plain(at.get("username")), _tls(at.get("ssl_enabled"), at.get("ssl_config")),
            _tunnel(at.get("ssh_config")), mongo["extra_hosts"], sign_in)


def require_for_source(before: Dict[str, Any], after: Dict[str, Any], stored: str, password: Any) -> None:
    if stored and not given(password) and of_source(before) != of_source(after):
        _refuse([SECRETS["password"]])


def of_destination(config: Dict[str, Any]) -> tuple:
    addresses = {k: _plain(v) for k, v in config.items() if _ADDRESS.search(k) and k != _WITH_ITS_LOGIN and _plain(v)}
    return addresses, _plain(config.get("username") or config.get("user")), _tls(config.get("ssl_enabled"), config.get("ssl_config"))


def require_for_destination(before: Dict[str, Any], after: Dict[str, Any], entered: Dict[str, Any]) -> None:
    """``entered``: what the request itself holds, the password included."""
    if of_destination(before) == of_destination(after):
        return
    stored = {**before, "password": before.get("password") or before.get("password_encrypted")}
    if missing := [label for name, label in SECRETS.items() if stored.get(name) and not given(entered.get(name))]:
        _refuse(missing)
