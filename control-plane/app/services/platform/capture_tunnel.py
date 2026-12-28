"""Which sources can be read through an SSH server. What cannot is refused with the reason before
it is saved, and again before it is tested or searched."""
from __future__ import annotations

from typing import Any, Dict, Optional

from app.config import CAPTURE_SOURCE_TYPES, settings
from app.services.platform import mongo_options
from app.utils import db_tls, ssh_tunnel
from app.utils.config_merge import merge_security_config

SECRETS = {"password": ("tunnel_password", "SSH password"), "key": ("tunnel_private_key", "private key")}


def why_no_tunnel(connector_type: Optional[str]) -> Optional[str]:
    """Why no source of this type can be behind an SSH server on this installation, or None."""
    kind = CAPTURE_SOURCE_TYPES.get((connector_type or "").lower())
    if kind is None:
        return "Sources of this type cannot be read through an SSH tunnel."
    if kind not in settings.capture_first_load_types:
        return (f"On this installation the first load of this type is not done by the capture worker, and nothing else can use an SSH tunnel. "
                f"An administrator can change it: add {kind} to CAPTURE_FIRST_LOAD.")
    return None


def why_not(connector_type: Optional[str], ssh: Optional[Dict[str, Any]], ssl_enabled: Optional[bool], ssl: Optional[Dict[str, Any]],
            config: Optional[Dict[str, Any]] = None) -> Optional[str]:
    """Why capture could not read a source with these settings, or None."""
    kind, wanted = CAPTURE_SOURCE_TYPES.get((connector_type or "").lower()), ssh_tunnel.is_wanted(ssh)
    try:
        mode = db_tls.mode_of(ssl_enabled, ssl)
    except db_tls.BadSettings as exc:
        return str(exc)
    if kind == "mongodb" and (reason := mongo_options.why_not(config, wanted)):
        return reason
    if not wanted:
        return None
    if reason := why_no_tunnel(connector_type):
        return reason
    if kind == "mysql" and mode == "verify-full":
        return "Through an SSH tunnel the host name in the certificate of a MySQL server cannot be checked. Choose the SSL mode verify-ca"
    if kind == "mongodb" and mode in ("verify-ca", "verify-full"):
        return "Through an SSH tunnel the certificate of a MongoDB server cannot be checked. Choose the SSL mode require"
    if not ssh.get("tunnel_username"):
        return "Enter the user name for the SSH server"
    try:
        port = int(ssh.get("tunnel_port") or 22)
    except (TypeError, ValueError):
        port = 0
    if not 1 <= port <= 65535:
        return "The port of the SSH server must be a number from 1 to 65535"
    if ssh.get("tunnel_auth_method") not in SECRETS:
        return "Choose how to log in to the SSH server: with a password or with a private key"
    secret, name = SECRETS[ssh["tunnel_auth_method"]]
    if not ssh.get(secret):
        return f"Enter the {name} for the SSH server"
    if ssh_tunnel.host_key(ssh.get("tunnel_host_key")) is None:
        return f"The SSH server {ssh['tunnel_host']} is not confirmed yet. Read its key, compare the fingerprint and confirm it"
    return None


def why_no_tls(connector_type: Optional[str], ssl_enabled: Optional[bool], ssl: Optional[Dict[str, Any]]) -> Optional[str]:
    """The readers from before the Rust capture worker have no TLS settings, so a source that needs TLS is not given to them."""
    kind = CAPTURE_SOURCE_TYPES.get((connector_type or "").lower())
    if kind is None or not db_tls.must_encrypt(ssl_enabled, ssl):
        return None
    return ("Only the capture worker honours the TLS settings of a source, and it does not do this first load. "
            f"Add {kind} to CAPTURE_FIRST_LOAD and, for a PostgreSQL destination, set its snapshot mode to transform_worker. "
            "Or switch TLS off for this source.")


def not_honoured(connector_type: Optional[str], config: Optional[Dict[str, Any]], ssl_enabled: Optional[bool] = False,
                 ssl: Optional[Dict[str, Any]] = None) -> Optional[str]:
    """Settings that the other loaders would ignore. Sources that already have them are not refused here."""
    kind = CAPTURE_SOURCE_TYPES.get((connector_type or "").lower())
    if kind and kind not in settings.capture_first_load_types and (reason := why_no_tls(connector_type, ssl_enabled, ssl)):
        return reason
    if CAPTURE_SOURCE_TYPES.get((connector_type or "").lower()) != "mongodb" or "mongodb" in settings.capture_first_load_types:
        return None
    given = mongo_options.for_worker(config)
    if given["read_preference"] or given["extra_hosts"] or given["uri_params"]:
        return ("On this installation the first load of MongoDB is not done by the capture worker, and it would ignore the read preference, "
                "more members and URI parameters. Leave them out, or ask an administrator to add mongodb to CAPTURE_FIRST_LOAD.")
    return None


def merged(before: Optional[Dict[str, Any]], given: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """The settings after a change. For another SSH server the login and the key are asked for again:
    otherwise somebody could send a stored password to a server of their own."""
    def address(ssh: Dict[str, Any]) -> tuple:
        return str(ssh.get("tunnel_host") or "").strip().lower(), str(ssh.get("tunnel_port") or 22)

    after = merge_security_config(before, given)
    if before and after and address(before) != address(after):
        for key in ("tunnel_password", "tunnel_private_key", "tunnel_passphrase", "tunnel_host_key"):
            if not (given or {}).get(key):
                after.pop(key, None)
    return after


def why_not_connect(connector_type: str, stored: Dict[str, Any]) -> Optional[str]:
    """The same for a source of the connect service."""
    if stored.get("ssh") and connector_type == "sqlserver" and stored.get("instance") and not stored.get("port"):
        return "Through an SSH tunnel a named instance cannot be looked up. Enter the port of the instance"
    return None
