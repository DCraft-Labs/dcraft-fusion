"""The API with a real PostgreSQL and a real Redis. Skipped without them; both are emptied:

    CONNECT_TEST_DATABASE=postgresql://... CONNECT_TEST_REDIS=redis://127.0.0.1:6379/9 pytest control-plane/tests/connect_live

The database needs all migrations (``alembic upgrade head``).
"""
import os
import re
import uuid

import pytest

DATABASE, REDIS = os.getenv("CONNECT_TEST_DATABASE"), os.getenv("CONNECT_TEST_REDIS")
if not (DATABASE and REDIS):
    collect_ignore_glob = ["test_*.py"]
else:
    if not re.match(r"^postgresql://[^@]+@(127\.0\.0\.1|localhost):\d+/", DATABASE):
        raise RuntimeError("These tests empty tables, so they only run against a database on this computer")
    os.environ.update(DATABASE_URL=DATABASE, REDIS_URL=REDIS, WORKER_SHARED_SECRET="test-secret", APP_ENV="development",
                      CAPTURE_FIRST_LOAD="mongodb,mysql,postgres", ADMIN_PASSWORD="Test-" + uuid.uuid4().hex, ADMIN_EMAIL="admin@example.com")


@pytest.fixture(scope="session")
def app():
    from app import seed
    from app.config import settings
    from app.database import SessionLocal
    from app.main import app

    settings.WORKER_SHARED_SECRET = "test-secret"
    with SessionLocal() as db:
        seed.run_seed(db)
    return app


@pytest.fixture
def db(app):
    from sqlalchemy import text

    from app.database import SessionLocal

    with SessionLocal() as session:
        session.execute(text("truncate streams, connections, sources, destinations, alerts, connect_reloads cascade"))
        session.commit()
        yield session


@pytest.fixture
def redis_client():
    import redis

    client = redis.from_url(REDIS, decode_responses=True)
    client.flushdb()
    yield client
    client.flushdb()


def _client(app, user):
    from fastapi.testclient import TestClient

    from app.auth.jwt import create_access_token

    token = create_access_token(user_id=user.user_id, username=user.username, is_superuser=user.is_superuser)
    client = TestClient(app, base_url="http://test/api/v1", headers={"Authorization": f"Bearer {token}"})
    client.user = user
    return client


@pytest.fixture
def api(app, db):
    from app.models.auth import User

    return _client(app, db.query(User).filter(User.is_superuser.is_(True)).first())


@pytest.fixture
def worker(app):
    from fastapi.testclient import TestClient

    return TestClient(app, base_url="http://test/api/v1/internal", headers={"X-Worker-Token": "test-secret"})


@pytest.fixture
def world(api, db, monkeypatch):
    from app.api import connections

    async def nothing(*_a, **_k):
        return None

    monkeypatch.setattr(connections, "_start_streaming", nothing)
    return World(api, db)


class World:
    def __init__(self, api, db):
        self.api, self.db = api, db

    def _definition(self, category, kind):
        from app.models.connector import ConnectorDefinition

        found = self.db.query(ConnectorDefinition).filter(ConnectorDefinition.category == category, ConnectorDefinition.connector_type == kind).first()
        assert found is not None, (category, kind)
        return found.connector_id

    def source(self, kind="postgres"):
        from app.models.source_destination import Source

        row = Source(source_name=f"s {uuid.uuid4().hex[:6]}", connector_definition_id=self._definition("source", kind), connector_version="1", host="db.example.com",
                     port=5432, database_name="d", username="u", password_encrypted="x", status="active", config={},
                     bank_id=self.api.user.bank_id, sub_tenant_id=self.api.user.sub_tenant_id)
        self.db.add(row)
        self.db.commit()
        return row

    def destination(self, kind, **config):
        from app.models.source_destination import Destination

        config = config if kind in ("postgresql", "iceberg") else {"connect": config}
        row = Destination(destination_name=f"d {uuid.uuid4().hex[:6]}", connector_definition_id=self._definition("destination", kind), connector_version="1",
                          status="active", connection_config=config, bank_id=self.api.user.bank_id, sub_tenant_id=self.api.user.sub_tenant_id)
        self.db.add(row)
        self.db.commit()
        return row

    def connect(self, source, destination, *tables, status="active", to="out"):
        """A table is "name" or "name:name at the destination"."""
        answer = self.api.post("/connections", json={
            "connection_name": f"c {uuid.uuid4().hex[:6]}", "source_id": str(source.source_id), "destination_id": str(destination.destination_id),
            "sync_mode": "cdc", "sync_type": "CDC", "status": status, "streams": [self.stream(t, to) for t in tables]})
        self.db.rollback()
        return answer

    @staticmethod
    def stream(table, to="out"):
        name, _, target = table.partition(":")
        return {"stream_name": name, "source_table_name": name, "source_schema_name": "public", "destination_table_name": target or name,
                "destination_schema_name": to, "primary_keys": ["id"]}
