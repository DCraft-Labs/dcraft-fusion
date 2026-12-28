"""SSH tunnels to sources. The key of the SSH server is always checked: a person has confirmed it
once, and it is stored with the source. Whoever could pose as that server would otherwise read the
login of the database, or everything that is copied."""
from __future__ import annotations

import base64
import binascii
import hashlib
import io
import re
import socket
import threading
import time
from contextlib import contextmanager
from typing import Any, Dict, Iterator, NamedTuple, Optional, Tuple

from app.utils import addresses
from app.utils.public_http import BlockedAddress

SECONDS = 10
_LINE = re.compile(r"(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(?:256|384|521)) ([A-Za-z0-9+/]+={0,2})")
_READ_KEY = "Read the key of the SSH server and confirm it"


class TunnelFailed(Exception):
    """With the reason, in words for the person who set the tunnel up."""


class HostKey(NamedTuple):
    line: str         # "ssh-ed25519 AAAA...", as stored
    fingerprint: str  # "SHA256:...", as ssh-keygen -l prints it


class TunnelEnd(str):
    """The address of this end of a tunnel. It is this machine, which nobody may type as an address."""


def is_wanted(ssh: Optional[Dict[str, Any]]) -> bool:
    return bool((ssh or {}).get("tunnel_host"))


def host_key(line: Any) -> Optional[HostKey]:
    """A stored key, or None when it is not one."""
    found = _LINE.fullmatch(str(line or "").strip())
    if found is None:
        return None
    try:
        raw = base64.b64decode(found[2], validate=True)
    except binascii.Error:
        return None
    if raw[4:4 + len(found[1])] != found[1].encode():  # the key begins with its own type
        return None
    return HostKey(found[0], "SHA256:" + base64.b64encode(hashlib.sha256(raw).digest()).decode().rstrip("="))


def read_host_key(host: str, port: int) -> HostKey:
    """The key an SSH server shows now. Nothing is known about it yet: a person has to compare it."""
    import paramiko

    try:
        with addresses.dial(host, port, SECONDS) as connection:
            transport = paramiko.Transport(connection)
            try:
                transport.start_client(timeout=SECONDS)
                key = transport.get_remote_server_key()
            finally:
                transport.close()
    except BlockedAddress as exc:
        raise TunnelFailed(f"{host}:{port}: {exc}") from exc
    except (OSError, EOFError, paramiko.SSHException) as exc:
        raise TunnelFailed(f"No SSH server answered at {host}:{port}") from exc
    shown = host_key(f"{key.get_name()} {key.get_base64()}")
    if shown is None:
        raise TunnelFailed(f"The SSH server has a key of the type {key.get_name()}, which is not supported. Use Ed25519, ECDSA or RSA")
    return shown


def private_key(text: str, passphrase: Optional[str]) -> Any:
    import paramiko

    for kind in (paramiko.Ed25519Key, paramiko.ECDSAKey, paramiko.RSAKey):
        try:
            return kind.from_private_key(io.StringIO(text.strip() + "\n"), password=passphrase or None)
        except Exception:  # the text can hold parts of the key, so it is not passed on
            continue
    raise TunnelFailed("The private key cannot be read. Use Ed25519, ECDSA or RSA in PEM or OpenSSH format, and check its passphrase")


def _log_in(ssh: Dict[str, Any]) -> Any:
    """A paramiko transport to the SSH server, which has shown the confirmed key before the login was sent."""
    import paramiko

    server, at = str(ssh["tunnel_host"]).strip(), int(ssh.get("tunnel_port") or 22)
    known = host_key(ssh.get("tunnel_host_key"))
    if known is None:
        raise TunnelFailed(f"The SSH server {server} is not confirmed yet. {_READ_KEY}")
    kind, text = known.line.split(" ")
    if ssh.get("tunnel_auth_method") == "key":
        login = {"pkey": private_key(ssh.get("tunnel_private_key") or "", ssh.get("tunnel_passphrase"))}
    else:
        login = {"password": ssh.get("tunnel_password") or ""}
    try:
        transport = paramiko.Transport(addresses.dial(server, at, SECONDS))
    except BlockedAddress as exc:
        raise TunnelFailed(f"{server}:{at}: {exc}") from exc
    except (OSError, paramiko.SSHException) as exc:
        raise TunnelFailed(f"No SSH server answered at {server}:{at}") from exc
    transport.banner_timeout = transport.handshake_timeout = transport.auth_timeout = SECONDS
    try:
        transport.connect(hostkey=paramiko.PKey.from_type_string(kind, base64.b64decode(text)), username=ssh.get("tunnel_username") or "", **login)
        transport.set_keepalive(15)
        return transport
    except paramiko.AuthenticationException as exc:
        transport.close()
        raise TunnelFailed(f"The SSH server {server} refused the login") from exc
    except (OSError, EOFError, paramiko.SSHException) as exc:
        transport.close()
        raise TunnelFailed(_why(server, at, known)) from exc


def _why(server: str, at: int, known: HostKey) -> str:
    shown = read_host_key(server, at)
    if shown != known:
        return (f"The SSH server {server} shows another key than the one that was confirmed: {shown.fingerprint} instead of {known.fingerprint}. "
                "If the server was set up again, read its key again and confirm it. Otherwise somebody may be posing as it")
    return f"The connection to the SSH server {server} broke off"


@contextmanager
def source_tunnel(ssh: Optional[Dict[str, Any]], host: str, port: int) -> Iterator[Tuple[str, int]]:
    """Where to connect to: the source itself, or this end of its tunnel. The drivers' helpers (``pg_address``,
    ``db_tls.mysql_connect``, ``mongo_options.client``) refuse a source inside this installation."""
    if not is_wanted(ssh):
        yield host, port
        return
    import paramiko

    transport = _log_in(ssh)
    try:
        try:
            transport.open_channel("direct-tcpip", (host, port), ("127.0.0.1", 0), timeout=SECONDS).close()
        except paramiko.SSHException as exc:
            raise TunnelFailed(f"The SSH server {ssh['tunnel_host']} cannot reach {host}:{port}") from exc
        with socket.create_server(("127.0.0.1", 0)) as listener:
            listener.settimeout(1)  # on Linux, closing it does not wake the thread that waits
            threading.Thread(target=_accept, args=(listener, transport, (host, port)), daemon=True).start()
            yield TunnelEnd("127.0.0.1"), listener.getsockname()[1]
    finally:
        transport.close()


def _accept(listener: socket.socket, transport: Any, target: Tuple[str, int]) -> None:
    while True:
        try:
            connection, peer = listener.accept()
        except TimeoutError:
            if not transport.is_active():
                return
            continue
        except OSError:  # closed: the tunnel is no longer needed
            return
        try:
            channel = transport.open_channel("direct-tcpip", target, peer, timeout=SECONDS)
        except Exception:  # the driver sees a closed connection and reports it
            connection.close()
            continue
        for a, b in ((connection, channel), (channel, connection)):
            threading.Thread(target=_copy, args=(a, b), daemon=True).start()


def _copy(a: Any, b: Any) -> None:
    try:
        while data := a.recv(65_536):
            b.sendall(data)
    except (OSError, EOFError):
        pass
    finally:
        a.close()
        b.close()


def check(ssh: Dict[str, Any]) -> Tuple[bool, str, Optional[int]]:
    """Whether the login to the SSH server works. The database is not called."""
    if not is_wanted(ssh):
        return False, "Enter the SSH server", None
    begun = time.monotonic()
    try:
        _log_in(ssh).close()
        return True, f"Logged in to {ssh['tunnel_host']}, which showed the confirmed key", int((time.monotonic() - begun) * 1000)
    except TunnelFailed as exc:
        return False, str(exc), None
