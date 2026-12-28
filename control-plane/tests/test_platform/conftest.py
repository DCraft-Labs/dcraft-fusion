"""Tests of the platform modules against a real PostgreSQL, whose types and queries SQLite does not have.

They need an empty server that may be changed:
PLATFORM_TEST_DATABASE_URL=postgresql://user:password@127.0.0.1:25432/postgres
Each run makes a database of its own and drops it afterwards.
"""
import os
import uuid
from contextlib import contextmanager

import pytest
from sqlalchemy import create_engine, text
from sqlalchemy.engine import make_url
from sqlalchemy.orm import sessionmaker

URL = os.getenv("PLATFORM_TEST_DATABASE_URL")
os.environ.setdefault("PERSON_HASH_KEY", "test-key-" + "k" * 32)


@contextmanager
def a_database():
    """An empty database with all tables, dropped at the end."""
    if not URL:
        pytest.skip("PLATFORM_TEST_DATABASE_URL is not set")
    import app.main  # noqa: F401  (all models)
    from app.models.base import BaseModel
    name = f"test_{uuid.uuid4().hex[:12]}"
    server = create_engine(URL, isolation_level="AUTOCOMMIT")
    with server.connect() as c:
        c.execute(text(f"CREATE DATABASE {name}"))
    made = create_engine(make_url(URL).set(database=name))
    try:
        with made.begin() as c:
            c.execute(text('CREATE EXTENSION IF NOT EXISTS "uuid-ossp"'))
        BaseModel.metadata.create_all(made)
        yield made
    finally:
        made.dispose()
        with server.connect() as c:
            c.execute(text(f"DROP DATABASE {name} WITH (FORCE)"))


@pytest.fixture(scope="session")
def engine():
    with a_database() as made:
        yield made


@pytest.fixture
def db(engine):
    """Its commits stay inside one transaction that is undone at the end."""
    outer = engine.connect()
    undo = outer.begin()
    session = sessionmaker(bind=outer, join_transaction_mode="create_savepoint")()
    yield session
    session.close()
    undo.rollback()
    outer.close()


@pytest.fixture
def world(db):
    return World(db)


class World:
    """One customer with sources, destinations and connections."""

    def __init__(self, db):
        self.db, self.bank, self.user, self.approver = db, uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        self.kinds = {}

    def add(self, row):
        self.db.add(row)
        self.db.flush()
        return row

    def kind(self, name, category):
        from app.models.connector import ConnectorDefinition
        if (name, category) not in self.kinds:
            self.kinds[name, category] = self.add(ConnectorDefinition(
                connector_name=f"{name} {category}", connector_type=name, category=category, latest_version="1")).connector_id
        return self.kinds[name, category]

    def destination(self, kind, config=None):
        from app.models.source_destination import Destination
        return self.add(Destination(destination_name=f"{kind}-{uuid.uuid4().hex[:6]}", connector_definition_id=self.kind(kind, "destination"),
                                    connector_version="1", connection_config=config or {}, bank_id=self.bank))

    def connect(self, dest, table="People", schema="Sales", steps=None, status="active"):
        from app.models.connection import Connection, Stream
        from app.models.source_destination import Source
        source = self.add(Source(source_name=f"s-{uuid.uuid4().hex[:6]}", connector_definition_id=self.kind("mongodb", "source"), connector_version="1",
                                 host="h", port=1, database_name="d", username="u", password_encrypted="x", bank_id=self.bank))
        conn = self.add(Connection(connection_name=f"c-{uuid.uuid4().hex[:6]}", source_id=source.source_id, destination_id=dest.destination_id,
                                   sync_mode="cdc", sync_type="CDC", bank_id=self.bank, status=status))
        self.add(Stream(connection_id=conn.connection_id, stream_name=table, source_schema_name="src", source_table_name=table,
                        destination_table_name=table, destination_schema_name=schema, sync_mode="cdc", is_enabled=True,
                        primary_keys=["id"], transform_overrides={"transforms": steps or []}))
        return conn

    def columns(self, conn, *names, table="People"):
        from app.models.platform import TableSchema
        return self.add(TableSchema(connection_id=conn.connection_id, source_schema="src", source_table=table, fingerprint=uuid.uuid4().hex,
                                    columns=[{"name": n, "type": "string"} for n in names], primary_keys=["id"], bank_id=self.bank))

    def person_key(self, column, ref="sales.people"):
        from app.models.platform import TableRule
        return self.add(TableRule(table_ref=ref, person_key=column, bank_id=self.bank))

    def request(self, person):
        from datetime import timedelta
        from app.models.platform import ErasureRequest
        from app.services.platform import privacy
        from app.utils.crypto import encrypt_secret
        return self.add(ErasureRequest(bank_id=self.bank, person_encrypted=encrypt_secret(person), person_hash=privacy.person_hash(person),
                                       status="approved", deadline=privacy.now() + timedelta(days=30), requested_by=self.user,
                                       approved_by=self.approver, approved_at=privacy.now(), plan={"reason": "asked"}))


@pytest.fixture
def api(db, world):
    """Calls the routes as one of two people: ``api.asks`` and ``api.approves``."""
    from types import SimpleNamespace

    from fastapi.testclient import TestClient

    from app.api.platform.deps import worker_token
    from app.auth.dependencies import CurrentUser, get_current_user
    from app.database import get_db
    from app.main import app
    from app.models.platform import ModuleSetting
    world.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=world.bank))
    db.commit()  # a route that rolls back must not undo this
    now = {"user": world.user}
    app.dependency_overrides.update({
        get_db: lambda: db, worker_token: lambda: None,
        get_current_user: lambda: CurrentUser(user_id=now["user"], username="t", email="t@example.test", bank_id=world.bank,
                                              sub_tenant_id=None, is_superuser=True, roles=[], permissions=[])})
    client = TestClient(app)  # not entered: the start-up jobs of the app stay off

    def as_(user):
        def call(method, path, **more):
            now["user"] = user
            return client.request(method, f"/api/v1{path}", **more)
        return call

    yield SimpleNamespace(asks=as_(world.user), approves=as_(world.approver))
    app.dependency_overrides.clear()
