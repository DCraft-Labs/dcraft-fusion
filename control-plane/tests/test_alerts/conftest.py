"""Fixtures of the alert tests on PostgreSQL. The shared ones are in tests/api_fixtures.py."""
from datetime import datetime, timedelta, timezone

import pytest

from app.models.alerting import NotificationChannel
from app.models.system import Alert
from app.services.alerts import channels

from ..api_fixtures import *  # noqa: F401,F403
from ..test_connections.conftest import make_connection, sample_connection, sample_stream  # noqa: F401


def ago(minutes):
    return datetime.now(timezone.utc) - timedelta(minutes=minutes)


@pytest.fixture
def sent(monkeypatch):
    """Everything that would have left the computer: ``(channel type, note)``."""
    out = []
    monkeypatch.setattr(channels, "send", lambda kind, config, note: out.append((kind, note)) or channels.Result(True, code="202"))
    return out


@pytest.fixture
def make_channel(db_session, sample_tenant):
    def make(kind="slack", **fields):
        row = NotificationChannel(**{"channel_name": f"{kind} channel", "channel_type": kind, "config": {}, "created_at": ago(10_000),
                                     "sub_tenant_id": sample_tenant, **fields})
        db_session.add(row)
        db_session.commit()
        return row
    return make


@pytest.fixture
def make_alert(db_session, sample_tenant):
    def make(kind="capture_stopped", minutes=10, **fields):
        row = Alert(**{"alert_type": kind, "severity": "error", "title": kind, "message": "text", "triggered_at": ago(minutes),
                       "acknowledged": False, "resolved": False, "sub_tenant_id": sample_tenant, **fields})
        db_session.add(row)
        db_session.commit()
        return row
    return make
