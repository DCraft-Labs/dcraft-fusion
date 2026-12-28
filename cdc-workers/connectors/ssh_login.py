"""The login to an SSH server in front of a source. Its key was confirmed by a person and is
stored with the source: without that, or when the server shows another key, nothing is sent to it."""
from __future__ import annotations

import base64
import io
from typing import Any, Dict


def known_host_key(ssh: Dict[str, Any]) -> Any:
    import paramiko

    kind, _, text = str(ssh.get("tunnel_host_key") or "").strip().partition(" ")
    if not text:
        raise ValueError(f"The SSH server {ssh.get('tunnel_host')} is not confirmed yet. Edit the source, read the key of the server and confirm it")
    try:
        return paramiko.PKey.from_type_string(kind, base64.b64decode(text))
    except Exception as exc:
        raise ValueError(f"The stored key of the SSH server {ssh.get('tunnel_host')} cannot be read") from exc


def login(ssh: Dict[str, Any]) -> Dict[str, Any]:
    """``pkey`` or ``password``, as paramiko takes them."""
    import paramiko

    if ssh.get("tunnel_auth_method", "key") != "key":
        return {"password": ssh.get("tunnel_password") or ""}
    text = str(ssh.get("tunnel_private_key") or "").strip() + "\n"
    for kind in (paramiko.Ed25519Key, paramiko.ECDSAKey, paramiko.RSAKey):
        try:
            return {"pkey": kind.from_private_key(io.StringIO(text), password=ssh.get("tunnel_passphrase") or None)}
        except Exception:  # the text can hold parts of the key, so it is not passed on
            continue
    raise ValueError("The private key for the SSH server cannot be read. Use Ed25519, ECDSA or RSA, and check its passphrase")
