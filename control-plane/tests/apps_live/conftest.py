"""The real control plane, the real connect service, PostgreSQL with pgvector and Redis. Only the
vendors and the embedding server are played, because no accounts exist for tests.

    PLATFORM_TEST_DATABASE=postgresql://...  CONNECT_BIN=/path/connect  pytest control-plane/tests/apps_live

The database must have all migrations. ``redis-server`` must be installed. Otherwise the tests are skipped.
"""
import os
import re
import shutil
import socket
import subprocess
import threading
import time
import uuid

import pytest

DATABASE, CONNECT, REDIS = os.getenv("PLATFORM_TEST_DATABASE"), os.getenv("CONNECT_BIN"), shutil.which("redis-server")
SECRET = "test-secret"


def _port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


if not (DATABASE and CONNECT and REDIS and shutil.which("redis-cli")):
    collect_ignore_glob = ["test_*.py"]
else:
    if not re.match(r"^postgresql://[^@]+@(127\.0\.0\.1|localhost):\d+/", DATABASE):
        raise RuntimeError("These tests empty tables, so they only run against a database on this computer")
    PORTS = {"redis": _port(), "api": _port(), "connect": _port(), "hooks": _port()}
    os.environ.update(DATABASE_URL=DATABASE, WORKER_SHARED_SECRET=SECRET, APP_ENV="development", ADMIN_EMAIL="admin@example.com",
                      REDIS_URL=f"redis://127.0.0.1:{PORTS['redis']}/0", ADMIN_PASSWORD="Test-" + uuid.uuid4().hex,
                      CONNECT_URL=f"http://127.0.0.1:{PORTS['connect']}")


def until(check, what, seconds: float = 40) -> float:
    """Wait for something and return how many seconds it took. ``what`` may be a function: it is asked at the end."""
    begin, last = time.monotonic(), None
    while time.monotonic() - begin < seconds:
        try:
            last = check()
            if last:
                return time.monotonic() - begin
        except Exception as exc:  # noqa: BLE001 - not there yet
            last = exc
        time.sleep(0.05)
    raise AssertionError(f"{what() if callable(what) else what} did not happen in {seconds} seconds: {last!r}")


@pytest.fixture(scope="session")
def server(tmp_path_factory):
    import httpx
    import uvicorn

    from app import seed
    from app.config import settings
    from app.database import SessionLocal, engine
    from app.main import app

    settings.WORKER_SHARED_SECRET, settings.CONNECT_URL = SECRET, os.environ["CONNECT_URL"]
    engine.echo = False
    with SessionLocal() as db:
        seed.run_seed(db)
    folder = tmp_path_factory.mktemp("apps")
    redis = subprocess.Popen([REDIS, "--port", str(PORTS["redis"]), "--bind", "127.0.0.1", "--save", "", "--dir", str(folder)],
                             stdout=subprocess.DEVNULL)
    api = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=PORTS["api"], log_level="warning", lifespan="off"))
    threading.Thread(target=api.run, daemon=True).start()
    until(lambda: api.started, "the start of the API")
    try:
        yield Service(folder, httpx)
    finally:
        redis.terminate()
        redis.wait(10)
        api.should_exit = True


class Service:
    """The connect service. ``log`` is what it wrote."""

    def __init__(self, folder, httpx):
        self.file, self.httpx, self.process = folder / "connect.log", httpx, None
        self.environment = {}

    def start(self):
        self.process = subprocess.Popen([CONNECT], stdout=open(self.file, "a"), stderr=subprocess.STDOUT, env={
            "PATH": os.environ["PATH"], "CONTROL_PLANE_URL": f"http://127.0.0.1:{PORTS['api']}", "WORKER_SHARED_SECRET": SECRET,
            "REDIS_URL": os.environ["REDIS_URL"], "CONNECT_LISTEN": f"127.0.0.1:{PORTS['connect']}",
            "CONNECT_WEBHOOK_LISTEN": f"127.0.0.1:{PORTS['hooks']}", "CONNECT_ALLOWED_INTERNAL_HOSTS": "127.0.0.1", "ALLOWED_INTERNAL_HOSTS": "127.0.0.1,localhost", "CONNECT_BATCH_WAIT_MS": "200",
            **self.environment})
        until(lambda: self.httpx.get(os.environ["CONNECT_URL"] + "/healthz").status_code == 200, "the start of the connect service")

    def stop(self):
        if self.process:
            self.process.terminate()
            self.process.wait(20)
            self.process = None

    def log(self) -> str:
        return self.file.read_text()


@pytest.fixture
def connect(server, db):
    server.start()
    yield server
    server.stop()


@pytest.fixture
def db(server):
    from sqlalchemy import text

    from app.database import SessionLocal

    subprocess.run([shutil.which("redis-cli"), "-p", str(PORTS["redis"]), "flushall"], check=True, stdout=subprocess.DEVNULL)
    with SessionLocal() as session:
        session.execute(text("truncate streams, connections, sources, destinations, connector_states, directories, directory_people, alerts, "
                             "table_schemas cascade"))
        session.execute(text("drop schema if exists search cascade"))
        session.commit()
        yield session


@pytest.fixture
def vendor():
    """A web server for the vendors: ``vendor.routes["/path"] = function(request) -> answer``."""
    from .vendors import Vendor

    played = Vendor()
    yield played
    played.close()


@pytest.fixture
def world(server, db):
    import httpx

    from app.auth.jwt import create_access_token
    from app.models.auth import User

    user = db.query(User).filter(User.is_superuser.is_(True)).first()
    token = create_access_token(user_id=user.user_id, username=user.username, is_superuser=True)
    with httpx.Client(base_url=f"http://127.0.0.1:{PORTS['api']}/api/v1", headers={"Authorization": f"Bearer {token}"}, timeout=30) as api:
        yield World(api, db)


class World:
    def __init__(self, api, db):
        self.api, self.db = api, db

    def call(self, method, path, body=None, status=(200, 201)):
        out = self.api.request(method, path, json=body)
        assert out.status_code in status, out.text
        return out.json()

    def source(self, kind, **settings):
        return self.call("POST", "/connect/sources", {"name": f"{kind} {uuid.uuid4().hex[:6]}", "connector_type": kind, "settings": settings})["id"]

    def store(self, vendor, text_columns, **settings):
        """A pgvector destination in the test's own database."""
        from sqlalchemy.engine import make_url

        at = make_url(DATABASE)
        return self.call("POST", "/connect/destinations", {"name": f"store {uuid.uuid4().hex[:6]}", "connector_type": "pgvector", "settings": {
            "host": at.host, "port": at.port, "database": at.database, "user": at.username, "password": at.password, "sslmode": "disable",
            "allow_http": True, "text_columns": text_columns, "embed_url": vendor.url + "/v1", "embed_model": "m", "embed_dimensions": 4, **settings}})["id"]

    def connection(self, source, destination, schema, tables):
        """``tables``: name to key columns. Active at once."""
        out = self.call("POST", "/connections", {
            "connection_name": f"c {uuid.uuid4().hex[:6]}", "source_id": source, "destination_id": destination, "sync_mode": "cdc", "sync_type": "CDC",
            "status": "draft", "streams": [{"stream_name": t, "source_schema_name": schema, "source_table_name": t, "destination_schema_name": "search",
                                            "destination_table_name": t, "primary_keys": keys} for t, keys in tables.items()]})
        self.call("POST", f"/connections/{out['connection_id']}/activate", {"validate_first": False})
        return out["connection_id"]

    def rows(self, sql, **values):
        from sqlalchemy import text

        self.db.rollback()
        return self.db.execute(text(sql), values).fetchall()

    def readers(self, table, column, value):
        """Who may see a document, as every search filters: (readers, limited to). None: not stored."""
        found = self.rows(f'select _cdc_readers, _cdc_limited_to from search."{table}" where "{column}" = :v', v=value)
        return (list(found[0][0]), list(found[0][1])) if found else None

    def alerts(self):
        return [f"{r[0]}: {r[1]} {r[2]}" for r in self.rows("select alert_type, title, message from alerts where not resolved")]
