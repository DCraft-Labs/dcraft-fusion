"""A source behind an SSH server: the first load and the live changes go through it, and a tunnel
that breaks costs neither rows nor the place in the log. Uses the OpenSSH server of this machine,
on a free local port and with keys made for the test.

    (cd cdc-worker-rust && cargo build && cd tunnel && go build -o ../target/debug/fusion-tunnel .)
    python -m pytest tests/integration/test_ssh_tunnel.py --noconftest -k mariadb
"""
from __future__ import annotations

import contextlib
import getpass
import os
import shutil
import signal
import subprocess
import time
from pathlib import Path

import pytest

from test_copy_once import begin, worker
from test_reload_keeps_deletes import WORKER, free_port, start, until  # noqa: F401

SSHD = Path("/usr/sbin/sshd")
HELPER = WORKER.parent / "fusion-tunnel"
pytestmark = pytest.mark.skipif(not (shutil.which("docker") and WORKER.exists() and HELPER.exists() and SSHD.exists()),
                                reason="needs Docker, sshd, a built cdc-worker-rust and fusion-tunnel")
KINDS = ["mariadb", "mysql", "postgres", "mongodb-oplog", "mongodb-stream"]
MORE = 20_000
FILL = {
    "mongodb": f"db.items.insertMany([...Array({MORE}).keys()].map(i => ({{_id: 'more' + i, name: 'm' + i}})))",
    "postgres": f"INSERT INTO items SELECT 'more' || i, 'm' || i FROM generate_series(0, {MORE - 1}) i",
    "mysql": f"SET SESSION cte_max_recursion_depth = {MORE}; INSERT INTO items WITH RECURSIVE n AS (SELECT 0 i UNION ALL SELECT i + 1 FROM n WHERE i < {MORE - 1}) SELECT CONCAT('more', i), CONCAT('m', i) FROM n",
    "mariadb": f"SET SESSION max_recursive_iterations = {MORE}; INSERT INTO items WITH RECURSIVE n AS (SELECT 0 i UNION ALL SELECT i + 1 FROM n WHERE i < {MORE - 1}) SELECT CONCAT('more', i), CONCAT('m', i) FROM n",
}


def below(pid: int) -> list:
    """The processes that this one started, and those that they started."""
    out = []
    for child in subprocess.run(["pgrep", "-P", str(pid)], capture_output=True, text=True).stdout.split():
        out += [int(child), *below(int(child))]
    return out


def end(pid: int) -> None:
    with contextlib.suppress(ProcessLookupError):
        os.kill(pid, signal.SIGKILL)


def lives(pid: int) -> bool:
    return subprocess.run(["ps", "-p", str(pid)], capture_output=True).returncode == 0


class Bastion:
    def __init__(self, folder: Path):
        self.folder, self.port, self.running = folder, free_port(), None
        for name in ("host", "user", "other"):
            subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(folder / name)], check=True)
        (folder / "allowed").write_text((folder / "user.pub").read_text())
        (folder / "config").write_text(
            f"Port {self.port}\nListenAddress 127.0.0.1\nHostKey {folder}/host\nAuthorizedKeysFile {folder}/allowed\nPidFile none\n"
            "StrictModes no\nUsePAM no\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nAllowTcpForwarding local\n")
        self.up()

    def key(self, name: str) -> str:
        return " ".join((self.folder / f"{name}.pub").read_text().split()[:2])

    def settings(self) -> dict:
        return {"tunnel_host": "127.0.0.1", "tunnel_port": self.port, "tunnel_username": getpass.getuser(), "tunnel_auth_method": "key",
                "tunnel_private_key": (self.folder / "user").read_text(), "tunnel_host_key": self.key("host")}

    def up(self) -> None:
        with open(self.folder / "sshd.log", "a") as log:
            self.running = subprocess.Popen([str(SSHD), "-D", "-e", "-f", str(self.folder / "config")], stdout=log, stderr=log)

    def down(self) -> None:
        """Also ends the connections that are open: each has processes of its own."""
        for pid in [self.running.pid, *below(self.running.pid)]:
            end(pid)
        self.running.wait()


@pytest.fixture
def bastion(tmp_path):
    folder = tmp_path / "ssh"
    folder.mkdir()
    made = Bastion(folder)
    yield made
    made.down()


def helpers() -> list:
    """The tunnels that this test's worker started."""
    return [pid for pid in below(os.getpid()) if str(HELPER) in subprocess.run(["ps", "-o", "command=", "-p", str(pid)], capture_output=True, text=True).stdout]


@pytest.mark.parametrize("kind", KINDS)
def test_a_tunnel_that_breaks_costs_nothing(kind, start, bastion, tmp_path, monkeypatch):  # noqa: F811
    monkeypatch.setenv("SSH_TUNNEL_PROGRAM", str(HELPER))
    db, plane, copy, port, mode = begin(kind, start, log=True)
    db.do(FILL[db.kind])
    plane.source.update(ssh_config=bastion.settings(), page_pause_ms=700)  # slow enough to be cut off in the middle
    log = tmp_path / "worker.log"

    with worker(plane, port, mode, tmp_path):
        until("a part of the first load", lambda: copy.read())
        breaks = 0
        while copy.loads == 0 and breaks < 3:
            before = len(copy.read())
            bastion.down()
            time.sleep(1)
            bastion.up()
            breaks += 1
            time.sleep(4)
            copy.read()
        assert breaks, "the load was over before the tunnel broke"
        until("the first load", lambda: copy.read() and copy.loads == 1, 120)
        assert copy.rows == db.rows() and len(copy.rows) > MORE
        print(f"{kind}: {breaks} breaks, {before} rows before the last one, {copy.loaded_rows} rows sent for {len(copy.rows)}")
        assert copy.loaded_rows < len(copy.rows) + before, "after a break it must go on, not begin again"

        bastion.down()
        db.change()
        time.sleep(4)
        assert copy.read() != db.rows(), "the changes came another way than through the tunnel"
        bastion.up()
        until("the changes from meanwhile", lambda: copy.read() == db.rows(), 90)

        killed = helpers()
        assert len(killed) == 1
        end(killed[0])
        db.do("db.items.insertOne({_id: 'new', name: 'live'})" if db.kind == "mongodb" else "INSERT INTO items VALUES ('new', 'live')")
        until("a change after the helper was killed", lambda: copy.read().get("new") == "live", 90)
        assert copy.rows == db.rows()
        assert copy.loads == 1 and not any(copy.begins) and copy.epochs == {1}, "it must go on where it was, without another load"
        assert not plane.stopped, plane.stopped
        last = helpers()
        assert last and last != killed
    until("the tunnel ends with its worker", lambda: not lives(last[0]), 10)
    text = log.read_text()
    assert "PRIVATE KEY" not in text and bastion.settings()["tunnel_private_key"].splitlines()[1] not in text


def test_a_server_with_another_key_stops_the_source(start, bastion, tmp_path, monkeypatch):  # noqa: F811
    monkeypatch.setenv("SSH_TUNNEL_PROGRAM", str(HELPER))
    db, plane, copy, port, mode = begin("postgres", start, log=True)
    plane.source["ssh_config"] = {**bastion.settings(), "tunnel_host_key": bastion.key("other")}
    with worker(plane, port, mode, tmp_path):
        until("the reason", lambda: plane.stopped)
        assert "key" in plane.stopped[0], plane.stopped
        assert copy.read() == {}
        plane.source["ssh_config"] = bastion.settings()  # somebody confirmed the right one
        until("the first load", lambda: copy.read() and copy.loads == 1)
        assert copy.rows == db.rows()


def test_a_server_that_stays_away_is_reported(start, bastion, tmp_path, monkeypatch):  # noqa: F811
    for name, value in {"SSH_TUNNEL_PROGRAM": str(HELPER), "SOURCE_FAILING_ALERT_SECONDS": "5", "SOURCE_RETRY_BACKOFF_MAX_SECONDS": "2"}.items():
        monkeypatch.setenv(name, value)
    db, plane, copy, port, mode = begin("postgres", start, log=True)
    plane.source["ssh_config"] = bastion.settings()
    with worker(plane, port, mode, tmp_path):
        until("the first load", lambda: copy.read() and copy.loads == 1)
        bastion.down()
        db.change()
        until("the report", lambda: plane.stopped)
        assert "SSH server" in plane.stopped[0], plane.stopped
        bastion.up()
        until("the changes from meanwhile", lambda: copy.read() == db.rows())
        until("the all-clear", lambda: ("running", "") in [(b["status"], b["reason"]) for path, b in plane.told if path.endswith("/capture-status")], 90)
