import socket
import sys

import pytest
from fastapi.testclient import TestClient

from app.config import settings
from app.database import get_db
from app.main import app
from tests import api_fixtures
from tests.api_fixtures import *  # noqa: F401,F403


class FakePipeline:
    """Collects the calls and answers them together."""

    def __init__(self, redis):
        self.redis, self.answers = redis, []

    def __getattr__(self, name):
        def call(*args, **kwargs):
            self.answers.append(getattr(self.redis, name)(*args, **kwargs))
            return self
        return call

    def __enter__(self):
        return self

    def __exit__(self, *_):
        pass

    def execute(self):
        return self.answers


class FakeRedis(api_fixtures.FakeRedis):
    def __enter__(self):
        return self

    def __exit__(self, *_):
        pass

    def pipeline(self, transaction=True):
        return FakePipeline(self)


@pytest.fixture
def fake_redis(monkeypatch):
    fake = FakeRedis()
    monkeypatch.setattr("redis.from_url", lambda *args, **kwargs: fake)
    return fake


@pytest.fixture
def dialled(monkeypatch):
    """Nothing leaves the computer. What a route tries to reach is kept here."""
    tried = []

    def refuse(*args, **kwargs):
        tried.append("a connection")
        raise ConnectionRefusedError("tests must not use the network")

    monkeypatch.setattr(socket.socket, "connect", refuse)
    monkeypatch.setattr(socket, "getaddrinfo", refuse)
    monkeypatch.setattr("psycopg2.connect", refuse)
    return tried


@pytest.fixture
def client(session_factory, fake_redis, capture_worker, dialled, monkeypatch):
    def one_session_per_request():
        with session_factory() as session:
            yield session

    for name, module in list(sys.modules.items()):  # an export opens its own session while it is sent
        if name.startswith("app.") and hasattr(module, "SessionLocal"):
            monkeypatch.setattr(module, "SessionLocal", session_factory)
    monkeypatch.setattr(settings, "PERSON_HASH_KEY", "a-key-for-tests-" * 2)
    monkeypatch.setattr(settings, "POLICYD_TOKEN", "a-token-for-tests")
    monkeypatch.setitem(app.dependency_overrides, get_db, one_session_per_request)
    return TestClient(app, raise_server_exceptions=False)
