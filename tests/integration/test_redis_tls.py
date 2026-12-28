"""One Redis address with TLS for every service, and a worker that says why when the certificate is wrong.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_redis_tls.py --noconftest
"""
from __future__ import annotations

import os
import secrets
import shutil
import subprocess

import pytest

from test_reload_keeps_deletes import WORKER, free_port, pytestmark, start, until  # noqa: F401
from stand_in import Plane

redis = pytest.importorskip("redis")
ROOT = WORKER.parents[3]


def certificates(folder) -> None:
    """An authority, and one certificate that serves as server and as client."""
    folder.mkdir()
    (folder / "ext").write_text("subjectAltName=IP:127.0.0.1\n")
    for command in (
        "req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=test-authority -keyout ca.key -out ca.crt",
        "req -newkey rsa:2048 -nodes -subj /CN=redis -keyout tls.key -out tls.csr",
        "x509 -req -in tls.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 -extfile ext -out tls.crt",
    ):
        subprocess.run(["openssl", *command.split()], cwd=folder, check=True, capture_output=True)
    for file in folder.iterdir():
        file.chmod(0o644)  # the server in the container is another user


def test_every_service_takes_the_same_address(start, tmp_path):  # noqa: F811
    ours, theirs = tmp_path / "ours", tmp_path / "theirs"
    certificates(ours)
    certificates(theirs)
    port, password = free_port(), secrets.token_hex(8)
    name = start("redis:7-alpine", port, 6379, {}, ["sleep", "600"])
    subprocess.run(["docker", "cp", f"{ours}/.", f"{name}:/tls"], check=True, capture_output=True)
    subprocess.run(["docker", "exec", "-d", name, "redis-server", "--port", "0", "--tls-port", "6379", "--tls-ca-cert-file", "/tls/ca.crt",
                    "--tls-cert-file", "/tls/tls.crt", "--tls-key-file", "/tls/tls.key", "--requirepass", password, "--protected-mode", "no"], check=True)

    def address(ca, client=ours) -> str:
        return (f"rediss://:{password}@127.0.0.1:{port}/0?ssl_ca_certs={ca}/ca.crt&ssl_certfile={client}/tls.crt"
                f"&ssl_keyfile={client}/tls.key&ssl_check_hostname=true")

    def answers(url) -> bool:
        try:
            return redis.from_url(url).ping()
        except redis.ConnectionError:
            return False

    until("Redis answers to Python", lambda: answers(address(ours)))
    assert not answers(address(theirs)) and not answers(address(ours, theirs))

    if shutil.which("go"):
        go = {**os.environ, "REDIS_TLS_TEST_URL": address(ours)}
        done = subprocess.run(["go", "test", "-count=1", "-run", "TestRealServer", "./internal/redisurl"], cwd=ROOT / "platform-go", env=go, capture_output=True, text=True)
        assert done.returncode == 0, done.stdout + done.stderr

    plane = Plane()

    def worker(url):
        env = {**os.environ, "CONTROL_PLANE_URL": plane.url, "WORKER_TOKEN": "t", "WORKER_ID": "w", "REDIS_URL": url, "CDC_EVENT_FORMAT": "2",
               "HTTP_PORT": str(free_port()), "CHECKPOINT_DB_PATH": str(tmp_path / "c.db"), "FALLBACK_DB_PATH": str(tmp_path / "f.db")}
        return subprocess.Popen([str(WORKER)], env=env, stdout=open(tmp_path / "worker.log", "a"), stderr=subprocess.STDOUT)

    running = worker(address(theirs))
    try:
        reason = until("the worker says why it waits", lambda: plane.last("stopped"), 60)
        assert "certificate" in reason and "Redis" in reason and password not in reason, reason
        running.kill()
        running.wait()
        plane.reports.clear()
        running = worker(address(ours))
        until("the worker writes its messages", lambda: plane.assigned and running.poll() is None and "cannot be used" not in
              (tmp_path / "worker.log").read_text().rsplit("starting, event format", 1)[1], 30)
        assert plane.last("stopped") is None
        assert password not in (tmp_path / "worker.log").read_text()
    finally:
        running.kill()
        running.wait()
        plane.close()

    missing = subprocess.run([str(WORKER)], env={**os.environ, "REDIS_URL": address(tmp_path / "nowhere"), "CHECKPOINT_DB_PATH": str(tmp_path / "c.db"),
                             "FALLBACK_DB_PATH": str(tmp_path / "f.db")}, capture_output=True, text=True, timeout=30)
    assert missing.returncode == 2 and "nowhere" in missing.stdout + missing.stderr
