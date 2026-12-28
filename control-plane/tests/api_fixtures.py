"""Fixtures for the tests of the sources, destinations and connections API.

They need PostgreSQL with the migrations applied (``alembic upgrade head``), at the address in
``TEST_DATABASE_URL``. Every test runs inside one transaction that is rolled back at the end: a
"commit" of the application only releases a savepoint, so the database stays as it was.

Nothing leaves the computer. Redis, the capture worker and Kubernetes are replaced, and any other
attempt to open a connection fails the test. The application's start-up code and background
services do not run.
"""
import os
import re
import socket
from types import SimpleNamespace
from uuid import uuid4, uuid5

import httpx
import pytest
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, inspect
from sqlalchemy.orm import sessionmaker

from app.auth.jwt import create_access_token
from app.config import settings
from app.database import get_db
from app.main import app
from app.models.auth import Permission, Role, User
from app.models.connector import ConnectorDefinition
from app.models.source_destination import Destination, Source
from app.utils.crypto import encrypt_secret

SOURCE_PASSWORD = "source-secret"
DESTINATION_PASSWORD = "destination-secret"
RESOURCES = ("sources", "destinations", "connections")


# ---------------------------------------------------------------------------
# Database
# ---------------------------------------------------------------------------

@pytest.fixture(scope="session")
def pg_engine():
    url = os.environ.get("TEST_DATABASE_URL")
    if not url:
        pytest.skip("TEST_DATABASE_URL is not set (a PostgreSQL database with the migrations applied)")
    engine = create_engine(url)
    if not inspect(engine).has_table("alembic_version"):
        pytest.fail("The database in TEST_DATABASE_URL has no tables. Run 'alembic upgrade head' on it first.")
    yield engine
    engine.dispose()


@pytest.fixture
def session_factory(pg_engine, monkeypatch):
    """Sessions that share one transaction, which is rolled back after the test."""
    with pg_engine.connect() as connection:
        transaction = connection.begin()
        factory = sessionmaker(bind=connection, autoflush=False, expire_on_commit=False,
                               join_transaction_mode="create_savepoint")
        # For code that opens its own session instead of using the one of the request.
        monkeypatch.setattr("app.database.SessionLocal", factory)
        yield factory
        transaction.rollback()


@pytest.fixture
def db_session(session_factory):
    """The test's own session. Requests use others, so call ``refresh`` to see what they stored."""
    with session_factory() as session:
        yield session


# ---------------------------------------------------------------------------
# The world outside
# ---------------------------------------------------------------------------

class FakeRedis:
    """The few Redis commands these endpoints use, in memory."""

    def __init__(self):
        self.values, self.hashes, self.lists, self.published = {}, {}, {}, []

    def publish(self, channel, message):
        self.published.append((channel, message))

    def lpush(self, key, value):
        self.lists.setdefault(key, []).insert(0, value)

    def set(self, key, value):
        self.values[key] = value

    def get(self, key):
        return self.values.get(key)

    def mget(self, keys):
        return [self.values.get(k) for k in keys]

    def exists(self, key):
        return int(key in self.values or key in self.lists)

    def xlen(self, key):
        return len(self.lists.get(key, ()))

    def ping(self):
        return True

    def close(self):
        pass

    def llen(self, key):
        return len(self.lists.get(key, ()))

    def lrange(self, key, start, end):
        return list(self.lists.get(key, ()))[start:None if end == -1 else end + 1]

    def delete(self, *keys):
        for key in keys:
            self.values.pop(key, None)

    def scan(self, cursor=0, match="*", count=None):
        pattern = re.compile(re.escape(match).replace(r"\*", ".*"))
        return 0, [k for k in self.values if pattern.fullmatch(k)]

    def hsetnx(self, key, field, value):
        return self.hashes.setdefault(key, {}).setdefault(field, value) is value

    def hdel(self, key, field):
        self.hashes.get(key, {}).pop(field, None)

    def hvals(self, key):
        return list(self.hashes.get(key, {}).values())


@pytest.fixture
def fake_redis(monkeypatch):
    fake = FakeRedis()
    monkeypatch.setattr("redis.from_url", lambda *args, **kwargs: fake)
    return fake


@pytest.fixture
def capture_worker(monkeypatch):
    """The capture worker's HTTP address. Nobody answers there unless ``up`` is set."""
    worker = SimpleNamespace(up=False, asked=[])

    def answer(url, **kwargs):
        worker.asked.append(url)
        if not worker.up:
            raise httpx.ConnectError("no worker in this test")
        return httpx.Response(200)

    monkeypatch.setattr(httpx, "get", answer)
    monkeypatch.setattr(httpx, "post", answer)
    return worker


@pytest.fixture
def no_network(session_factory, monkeypatch):
    """Fail the test when something tries to reach another computer, even if the error is swallowed."""
    attempts = []

    def refuse(*args, **kwargs):
        # The password can be among the arguments, so they are not shown.
        attempts.append("a connection")
        raise ConnectionRefusedError("tests must not use the network")

    monkeypatch.setattr(socket.socket, "connect", refuse)
    monkeypatch.setattr(socket, "getaddrinfo", refuse)
    monkeypatch.setattr("psycopg2.connect", refuse)  # it does not use Python's sockets
    yield
    assert not attempts, "the code under test tried to use the network"


@pytest.fixture
def client(session_factory, fake_redis, capture_worker, no_network, monkeypatch):
    """The API without its start-up code (``with TestClient(app)`` would start the background services)."""
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "")
    monkeypatch.delenv("OIDC_ISSUER", raising=False)

    def one_session_per_request():
        with session_factory() as session:
            yield session

    monkeypatch.setitem(app.dependency_overrides, get_db, one_session_per_request)
    return TestClient(app)


# ---------------------------------------------------------------------------
# People
# ---------------------------------------------------------------------------

@pytest.fixture
def sample_tenant():
    return uuid4()


def bank_of(tenant):
    """The customer that a tenant is a part of: the same one for the people and the rows of a test."""
    return uuid5(tenant, "bank") if tenant else None


@pytest.fixture
def make_user(db_session):
    """Create a user and return the headers for signing in as that user."""
    def make(actions, tenant=None, superuser=False):
        role = Role(role_name=f"role-{uuid4()}", display_name="Role", role_level="user")
        for resource in RESOURCES:
            for action in actions:
                name = f"{resource}:{action}"
                permission = db_session.query(Permission).filter_by(permission_name=name).first()
                role.permissions.append(permission or Permission(
                    permission_name=name, display_name=name, resource=resource, action=action))
        name = f"user-{uuid4()}"
        user = User(username=name, email=f"{name}@example.com", password_hash="cannot sign in with a password",
                    bank_id=bank_of(tenant), sub_tenant_id=tenant, is_superuser=superuser, roles=[role])
        db_session.add(user)
        db_session.commit()
        token = create_access_token(user.user_id, name, bank_id=user.bank_id, sub_tenant_id=tenant)
        return {"Authorization": f"Bearer {token}"}
    return make


@pytest.fixture
def admin_headers(make_user, sample_tenant):
    """May do everything with sources, destinations and connections of the sample tenant. Not a superuser."""
    return make_user(("read", "create", "update", "delete"), sample_tenant)


@pytest.fixture
def user_headers(make_user, sample_tenant):
    """May only read in the sample tenant."""
    return make_user(("read",), sample_tenant)


@pytest.fixture
def stranger_headers(make_user):
    """The administrator of another tenant."""
    return make_user(("read", "create", "update", "delete"), uuid4())


@pytest.fixture
def superuser_headers(make_user):
    """The first administrator of an installation: a superuser without a tenant."""
    return make_user((), superuser=True)


# ---------------------------------------------------------------------------
# Connector types, a source and a destination
# ---------------------------------------------------------------------------

@pytest.fixture
def make_connector(db_session):
    def make(category, connector_type, **fields):
        connector = ConnectorDefinition(
            connector_name=f"{connector_type} {category} {uuid4()}", connector_type=connector_type,
            category=category, latest_version="1.0.0", **{"supports_cdc": category == "source", **fields})
        db_session.add(connector)
        db_session.commit()
        return connector
    return make


@pytest.fixture
def mysql_source_connector(make_connector):
    return make_connector("source", "mysql")


@pytest.fixture
def postgres_dest_connector(make_connector):
    return make_connector("destination", "postgresql")


@pytest.fixture
def make_source(db_session, sample_tenant):
    def make(connector, **fields):
        source = Source(**{
            "source_name": "Orders MySQL", "connector_definition_id": connector.connector_id,
            "connector_version": "1.0.0", "host": "mysql.example.com", "port": 3306, "database_name": "shop",
            "username": "reader", "password_encrypted": encrypt_secret(SOURCE_PASSWORD),
            "status": "draft", "sub_tenant_id": sample_tenant, "bank_id": bank_of(fields.get("sub_tenant_id", sample_tenant)), **fields})
        db_session.add(source)
        db_session.commit()
        return source
    return make


@pytest.fixture
def make_destination(db_session, sample_tenant):
    def make(connector, **fields):
        destination = Destination(**{
            "destination_name": "Reporting PostgreSQL", "connector_definition_id": connector.connector_id,
            "connector_version": "1.0.0", "status": "draft", "sub_tenant_id": sample_tenant,
            "bank_id": bank_of(fields.get("sub_tenant_id", sample_tenant)),
            "connection_config": {
                "host": "postgres.example.com", "port": 5432, "database_name": "reports", "schema_name": "public",
                "username": "writer", "password_encrypted": encrypt_secret(DESTINATION_PASSWORD),
            }, **fields})
        db_session.add(destination)
        db_session.commit()
        return destination
    return make


@pytest.fixture
def sample_source(make_source, mysql_source_connector):
    return make_source(mysql_source_connector)


@pytest.fixture
def sample_destination(make_destination, postgres_dest_connector):
    return make_destination(postgres_dest_connector)
