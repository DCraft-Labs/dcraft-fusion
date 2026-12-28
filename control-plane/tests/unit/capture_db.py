"""A real Postgres for the capture tests, because they need its locks, JSON and upserts.

    createdb capture_test && DATABASE_URL=postgresql://…/capture_test alembic upgrade head
    CAPTURE_TEST_DATABASE_URL=postgresql://…/capture_test pytest control-plane/tests/unit
"""
import json
import os
import uuid
from types import SimpleNamespace
from urllib.parse import unquote, urlsplit

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, text
from sqlalchemy.orm import sessionmaker

from app.api import connections, internal, sources
from app.api.platform import capture_holds, capture_internal, capture_loads, capture_modes, capture_sources, capture_tables, connect, core, deps, transform_checks
from app.auth.dependencies import get_current_user
from app.config import settings
from app.database import get_db
from app.models.connection import Connection, Stream
from app.models.source_destination import Destination, Source

URL = os.environ.get("CAPTURE_TEST_DATABASE_URL", "")
needs_db = pytest.mark.skipif(not URL, reason="CAPTURE_TEST_DATABASE_URL is not set")
COLUMNS = ("id", "mail", "national_id", "created")


def _definition(db, kind, category):
    found = db.execute(text("SELECT connector_id FROM connector_definitions WHERE connector_type = :t AND category = :c"), {"t": kind, "c": category}).scalar()
    return found or db.execute(text("""INSERT INTO connector_definitions (connector_name, connector_type, category, latest_version, supports_cdc)
        VALUES (:c || ' ' || :t, :t, :c, '1', true) RETURNING connector_id"""), {"t": kind, "c": category}).scalar()


class World:
    """The routes that people and workers use, with one source that has a table ``app.people``."""

    def __init__(self, maker):
        self.maker, self.db = maker, maker()
        self.user = SimpleNamespace(user_id=uuid.uuid4(), username="boss", bank_id=None, sub_tenant_id=None, is_superuser=True, roles=["admin"],
                                    permissions=["platform:write"], has_permission=lambda *_: True)
        app = FastAPI()
        app.include_router(connections.router, prefix="/connections")
        app.include_router(core.router, prefix="/platform")
        app.include_router(capture_tables.router, prefix="/capture")
        app.include_router(capture_modes.router, prefix="/capture")
        app.include_router(capture_holds.router, prefix="/capture")
        app.include_router(capture_sources.router, prefix="/capture")
        app.include_router(sources.router, prefix="/sources")
        app.include_router(transform_checks.router, prefix="/contracts/transform-checks")
        for router in (internal.router, capture_loads.internal, capture_internal.internal):
            app.include_router(router, prefix="/internal")
        app.include_router(connect.internal, prefix="/internal/connect")

        def session():
            with maker() as db:
                yield db

        app.dependency_overrides[get_db] = session
        app.dependency_overrides[get_current_user] = lambda: self.user
        app.dependency_overrides[internal._verify_worker_token] = app.dependency_overrides[deps.worker_token] = lambda: "worker"
        self.app, self.http = app, TestClient(app)

    def source(self, kind="mysql", config=None):
        columns = [{"column_name": c, "data_type": "text", "is_primary_key": c == "id"} for c in COLUMNS]
        cache = {"schemas": [{"schema_name": "app", "tables": [{"table_name": t, "columns": columns} for t in ("people", "orders")]}]}
        row = Source(source_name=f"s-{uuid.uuid4().hex[:8]}", connector_definition_id=_definition(self.db, kind, "source"), connector_version="1",
                     host="db", port=1, database_name="app", username="u", password_encrypted="", status="active",
                     discovery_cache=cache, config=config or {})
        self.db.add(row)
        self.db.commit()
        return row.source_id

    def destination(self, kind="iceberg", **config):
        row = Destination(destination_name=f"d-{uuid.uuid4().hex[:8]}", connector_definition_id=_definition(self.db, kind, "destination"),
                          connector_version="1", connection_config=config, status="active")
        self.db.add(row)
        self.db.commit()
        return row.destination_id

    def connection(self, source, destination, status="active", **table):
        """An existing connection that copies ``app.people`` to ``lake.people``."""
        row = Connection(connection_name=f"c-{uuid.uuid4().hex[:8]}", source_id=source, destination_id=destination, status=status,
                         sync_mode="cdc", sync_type="CDC", initial_load_completed=True, initial_load_started_at=text("now()"))
        self.db.add(row)
        self.db.flush()
        stream = Stream(**{"connection_id": row.connection_id, "stream_name": "people", "source_schema_name": "app", "source_table_name": "people",
                           "destination_schema_name": "lake", "destination_table_name": "people", "sync_mode": "cdc", "is_enabled": True,
                           "primary_keys": ["id"], **table})
        self.db.add(stream)
        self.db.commit()
        return row.connection_id, stream.stream_id

    def change(self, connection, stream, **body):
        """As the edit page does it: a change of a running connection is checked, and a person says yes to what the check found."""
        checked = self.http.post("/contracts/transform-checks", json={"connection_id": str(connection), "stream_id": str(stream), **body})
        if checked.status_code == 200 and checked.json()["status"] == "needs_person":
            assert self.http.post(f"/contracts/transform-checks/{checked.json()['check_id']}/confirm").status_code == 200
        return self.http.patch(f"/connections/{connection}/streams/{stream}", json=body)

    def routes(self, source, **query):
        return self.http.get(f"/internal/workers/w/transform-route/{source}/app/people", params={"include_settings": "false", **query})

    def assigned(self, source):
        return next(s for s in self.http.get("/internal/workers/w/sources").json() if s["source_id"] == str(source))

    def registered(self, connection, *columns):
        self.db.execute(text("""INSERT INTO table_schemas (connection_id, source_schema, source_table, fingerprint, columns)
            VALUES (:c, 'app', 'people', :f, cast(:columns as jsonb))"""), {"c": connection, "f": uuid.uuid4().hex, "columns": json.dumps(
                [{"name": c, "type": "string", "nullable": c != "id", "precision": None, "scale": None} for c in columns])})
        self.db.commit()

    def all(self, sql, **values):
        self.db.rollback()
        return self.db.execute(text(sql), values).all()


def itself_as_source(world, monkeypatch):
    """The test database as a PostgreSQL source."""
    at, source = urlsplit(URL), world.source("postgres")
    row = world.db.get(Source, source)
    row.host, row.port, row.database_name, row.username = at.hostname, at.port, at.path[1:], at.username
    world.db.commit()
    monkeypatch.setattr(sources, "_decrypt_password", lambda _p: unquote(at.password or ""))
    return source


@pytest.fixture
def world(monkeypatch):
    if not URL.rsplit("/", 1)[-1].split("?")[0].endswith("_test"):
        pytest.exit("CAPTURE_TEST_DATABASE_URL must name a database that ends with _test: the tests empty it")
    engine = create_engine(URL)
    with engine.begin() as c:
        c.execute(text("TRUNCATE sources, destinations, connections, column_tags, table_rules, alerts, table_schemas, schema_change_events CASCADE"))
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mysql,postgres,mongodb")

    async def started(*_args, **_kw):
        return None

    monkeypatch.setattr(connections, "_start_streaming", started)
    made = World(sessionmaker(bind=engine, autoflush=False))
    yield made
    made.db.close()
    engine.dispose()
