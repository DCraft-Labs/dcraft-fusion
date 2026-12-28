"""The fixtures of the API tests are shared: see tests/api_fixtures.py."""
import pytest

from app.config import settings

from ..api_fixtures import *  # noqa: F401,F403


@pytest.fixture
def worker(client, monkeypatch):
    """Calls as the connect service."""
    monkeypatch.setattr(settings, "WORKER_SHARED_SECRET", "worker-secret")

    def call(method, path, **body):
        return client.request(method, "/api/v1/internal" + path, headers={"X-Worker-Token": "worker-secret"}, **({"json": body} if body else {}))
    return call


@pytest.fixture
def bank(db_session, admin_headers, sample_tenant):
    """The customer that ``admin_headers`` belongs to."""
    from app.models.auth import User

    return db_session.query(User.bank_id).filter(User.sub_tenant_id == sample_tenant).order_by(User.created_at).first()[0]
