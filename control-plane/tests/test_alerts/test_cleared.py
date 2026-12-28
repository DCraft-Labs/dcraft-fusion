"""The alert about changes set aside closes when nothing waits any more, and only then."""
from contextlib import contextmanager

import pytest

from app.services import load_dead_letters
from app.services.alerts import cleared


@pytest.fixture
def waiting(monkeypatch):
    """How many messages each dead letter stream holds."""
    lengths = {}

    class Client:
        def xlen(self, key):
            return lengths.get(key, 0)

    @contextmanager
    def connect():
        yield Client()

    monkeypatch.setattr(load_dead_letters, "connect", connect)
    return lengths


def test_closes_once_nothing_waits(db_session, sample_connection, make_alert, waiting):
    cid = sample_connection.connection_id
    alert = make_alert("sink_dead_letter", title="Changes are set aside", connection_id=cid)
    waiting[f"fusion:connect:dead:{cid}"] = 2
    cleared.run(db_session)
    assert not alert.resolved

    waiting.clear()
    cleared.run(db_session)
    db_session.refresh(alert)
    assert alert.resolved and alert.resolution_notes == "Nothing is set aside any more"


def test_leaves_other_alerts_open(db_session, sample_connection, make_alert, waiting):
    cid = sample_connection.connection_id
    left_out = make_alert("sink_dead_letter", title="Changes left out shop.orders", connection_id=cid)
    just_raised = make_alert("sink_dead_letter", minutes=0, title="Changes set aside shop.orders", connection_id=cid)
    cleared.run(db_session)
    assert not left_out.resolved and not just_raised.resolved
