"""An SSH server in this process, for tests: one user, and connections onwards to anywhere."""
import socket
import threading
from contextlib import contextmanager

import paramiko


class _Rules(paramiko.ServerInterface):
    def __init__(self, server):
        self.server, self.targets = server, {}

    def get_allowed_auths(self, username):
        return "password,publickey"

    def check_auth_password(self, username, password):
        self.server.passwords.append(password)
        return paramiko.AUTH_SUCCESSFUL if password == self.server.password else paramiko.AUTH_FAILED

    def check_auth_publickey(self, username, key):
        return paramiko.AUTH_SUCCESSFUL if key == self.server.user_key else paramiko.AUTH_FAILED

    def check_channel_direct_tcpip_request(self, chanid, origin, destination):
        if self.server.closed:
            return paramiko.OPEN_FAILED_CONNECT_FAILED
        self.targets[chanid] = destination
        return paramiko.OPEN_SUCCEEDED


class SshServer:
    def __init__(self):
        self.key, self.user_key, self.password, self.passwords = paramiko.ECDSAKey.generate(), paramiko.ECDSAKey.generate(), "let-me-in", []
        self.closed = False  # whether it refuses to connect onwards
        self.listener = socket.create_server(("127.0.0.1", 0))
        self.port = self.listener.getsockname()[1]
        threading.Thread(target=self._accept, daemon=True).start()

    @property
    def line(self):
        return f"{self.key.get_name()} {self.key.get_base64()}"

    def settings(self, **more):
        return {"tunnel_host": "127.0.0.1", "tunnel_port": self.port, "tunnel_username": "ops", "tunnel_auth_method": "password",
                "tunnel_password": self.password, "tunnel_host_key": self.line, **more}

    def _accept(self):
        while True:
            try:
                connection, _ = self.listener.accept()
            except OSError:
                return
            threading.Thread(target=self._serve, args=(connection,), daemon=True).start()

    def _serve(self, connection):
        transport, rules = paramiko.Transport(connection), _Rules(self)
        transport.add_server_key(self.key)
        try:
            transport.start_server(server=rules)
            while transport.is_active():
                channel = transport.accept(1)
                if channel is not None:
                    onwards = socket.create_connection(rules.targets[channel.get_id()])
                    for a, b in ((channel, onwards), (onwards, channel)):
                        threading.Thread(target=_copy, args=(a, b), daemon=True).start()
        except (paramiko.SSHException, EOFError, OSError):
            pass


def _copy(a, b):
    try:
        while data := a.recv(4096):
            b.sendall(data)
    except OSError:
        pass
    finally:
        b.close()


@contextmanager
def echo():
    """A "database" that answers what it is told."""
    listener = socket.create_server(("127.0.0.1", 0))

    def serve():
        while True:
            try:
                connection, _ = listener.accept()
            except OSError:
                return
            threading.Thread(target=_copy, args=(connection, connection), daemon=True).start()

    threading.Thread(target=serve, daemon=True).start()
    try:
        yield listener.getsockname()[1]
    finally:
        listener.close()
