"""Merge rules for partial updates of the JSON settings on sources and destinations.

A PATCH sends only the settings its form shows, so replacing the stored object would
delete everything else (certificates, replica set, saved tunnel password).
"""
from typing import Any, Dict, Optional

from app.utils import stored_secrets

# Never returned by the API; an update that leaves them out keeps the stored value.
SECRET_KEYS = ("tunnel_password", "tunnel_private_key", "tunnel_passphrase", "ssl_key", "client_key")
# Spellings an earlier edit screen wrote; the connection tester reads the right-hand names.
LEGACY_SSL_KEYS = {"ca_cert": "ssl_ca", "client_cert": "ssl_cert", "client_key": "ssl_key"}


def merge_config(current: Optional[Dict[str, Any]], incoming: Dict[str, Any]) -> Dict[str, Any]:
    """Keys in `incoming` win, `None` removes a key, anything not mentioned is kept."""
    merged = dict(current or {})
    for key, value in stored_secrets.keep_hidden(current, incoming).items():
        if value is None:
            merged.pop(key, None)
        else:
            merged[key] = value
    return merged


def merge_security_config(current: Optional[Dict[str, Any]], incoming: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """Same, except an empty object means the feature (SSL or SSH tunnel) was switched off."""
    if not incoming:
        return {}
    stored = dict(current or {})
    for old, new in LEGACY_SSL_KEYS.items():
        if old in stored:
            stored.setdefault(new, stored.pop(old))
    return merge_config(stored, incoming)


# Never returned from a destination's stored config; a blank value means "keep".
DESTINATION_SECRET_KEYS = (
    "password_encrypted",
    "aws_secret_access_key",
    "aws_session_token",
    "s3_secret_access_key",
    "s3_session_token",
    "catalog_oauth_token",
    "catalog_credential",
    "gcp_credentials_json",
    "sql_catalog_uri",  # holds the password of the database
)


def _connect_hidden(out: Dict[str, Any]) -> Dict[str, Any]:
    if isinstance(out.get("connect"), dict):
        out["connect"] = {k: "********" if isinstance(v, str) and v.startswith("sealed:") else v
                          for k, v in out["connect"].items()}
    return out


def _without(value: Optional[Dict[str, Any]], names: tuple) -> Optional[Dict[str, Any]]:
    return {k: v for k, v in value.items() if k not in names} if value else value


def redact_source_config(config: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """Settings as an answer may show them: secrets as stars."""
    return _connect_hidden(stored_secrets.shown(config) or {})


def redact_destination_config(config: Optional[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    if not config:
        return config
    out = _without(redact_source_config(config), DESTINATION_SECRET_KEYS)
    for key in ("ssl_config", "ssh_config"):
        if isinstance(out.get(key), dict):
            out[key] = _without(out[key], SECRET_KEYS)
    return out


def drop_blank_secrets(incoming: Dict[str, Any]) -> Dict[str, Any]:
    return {k: v for k, v in incoming.items() if not (k in DESTINATION_SECRET_KEYS and v in ("", None))}


def strip_secrets(value: Optional[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    """Settings of SSL or an SSH tunnel for an answer."""
    return _without(stored_secrets.shown(value), SECRET_KEYS)
