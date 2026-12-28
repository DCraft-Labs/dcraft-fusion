"""The TLS settings of a source or destination for the drivers of the control plane. The capture
worker reads them the same way (cdc-worker-rust/src/tls.rs), so a test finds what capture will find."""
from __future__ import annotations

import os
import ssl
import tempfile
from contextlib import contextmanager
from typing import Any, Dict, Iterator, List, Optional

from app.utils import addresses
from app.utils.ssh_tunnel import TunnelEnd

MODES = ("disable", "allow", "prefer", "require", "verify-ca", "verify-full")
_ALSO = {"disabled": "disable", "preferred": "prefer", "required": "require", "verify-identity": "verify-full"}


class BadSettings(ValueError):
    """The text is meant for the person who entered the settings."""


def mode_of(enabled: Any, config: Optional[Dict[str, Any]]) -> str:
    if not enabled:
        return "disable"
    given = str((config or {}).get("ssl_mode") or "require").strip().lower().replace("_", "-")
    mode = _ALSO.get(given, given)
    if mode not in MODES:
        raise BadSettings(f"The SSL mode '{given}' is not known. Use one of: {', '.join(MODES)}")
    return mode


def must_encrypt(enabled: Any, config: Optional[Dict[str, Any]]) -> bool:
    return mode_of(enabled, config) in ("require", "verify-ca", "verify-full")


def _pem(config: Dict[str, Any], key: str, label: str) -> Optional[str]:
    text = str(config.get(key) or "").strip()
    if text and "-----BEGIN" not in text:
        raise BadSettings(f"The {label} must be the text of a PEM file")
    return text or None


def _certificates(config: Dict[str, Any]) -> tuple:
    ca, cert, key = (_pem(config, k, label) for k, label in (
        ("ssl_ca", "CA certificate"), ("ssl_cert", "client certificate"), ("ssl_key", "private key of the client")))
    if bool(cert) != bool(key):
        raise BadSettings("A client certificate needs its private key, and the other way round")
    return ca, cert, key


@contextmanager
def _files(*texts: Optional[str]) -> Iterator[List[Optional[str]]]:
    """Private files for libraries that only take paths. Gone when the block ends."""
    paths: List[Optional[str]] = []
    try:
        for text in texts:
            if text is None:
                paths.append(None)
                continue
            fd, path = tempfile.mkstemp(suffix=".pem")  # only this user can read it
            paths.append(path)
            with os.fdopen(fd, "w") as out:
                out.write(text + "\n")
        yield paths
    finally:
        for path in paths:
            if path:
                os.unlink(path)


@contextmanager
def postgres(enabled: Any, config: Optional[Dict[str, Any]]) -> Iterator[Dict[str, str]]:
    """Arguments for psycopg2.connect. The files are needed only while it connects."""
    if not enabled:
        yield {}
        return
    mode = mode_of(enabled, config)
    ca, cert, key = _certificates(config or {})
    with _files(ca, cert, key) as (ca_file, cert_file, key_file):
        if mode.startswith("verify") and not ca_file:
            import certifi

            ca_file = certifi.where()
        given = {"sslmode": mode, "sslrootcert": ca_file, "sslcert": cert_file, "sslkey": key_file}
        yield {k: v for k, v in given.items() if v}


def context(enabled: Any, config: Optional[Dict[str, Any]]) -> Optional[ssl.SSLContext]:
    mode = mode_of(enabled, config)
    if mode == "disable":
        return None
    ca, cert, key = _certificates(config or {})
    made = ssl.create_default_context(cadata=ca)
    made.check_hostname = mode == "verify-full"
    # A CA that somebody entered is used, also when the mode does not ask for it (as libpq does).
    made.verify_mode = ssl.CERT_REQUIRED if ca or mode.startswith("verify") else ssl.CERT_NONE
    if cert:
        with _files(cert, key) as (cert_file, key_file):
            made.load_cert_chain(cert_file, key_file)
    return made


def mysql_connect(enabled: Any, config: Optional[Dict[str, Any]], **options: Any) -> Any:
    """Connects to the address that was checked. The certificate is compared with the name."""
    import pymysql
    from pymysql.constants import CLIENT

    def opened(kind: Any, **more: Any) -> Any:
        if isinstance(options["host"], TunnelEnd):
            return kind(**more, **options)
        connection = kind(defer_connect=True, **more, **options)
        way = addresses.dial(options["host"], int(options.get("port") or 3306), options.get("connect_timeout") or 10)
        way.settimeout(None)  # the driver sets the time limits of reading and writing itself
        connection.connect(way)
        return connection

    tls = context(enabled, config)
    if tls is None:
        return opened(pymysql.connect)
    if mode_of(enabled, config) in ("allow", "prefer"):
        return opened(pymysql.connect, ssl=tls)

    class Encrypted(pymysql.connections.Connection):
        """The driver goes on without TLS when the server, or somebody in between, says it has none."""

        def _get_server_information(self) -> None:
            super()._get_server_information()
            if not self.server_capabilities & CLIENT.SSL:
                raise pymysql.err.OperationalError(2026, "The server does not offer TLS")

    return opened(Encrypted, ssl=tls)
