"""The alerts the modules raise by themselves: all are in the written severity rule, seen, and sent."""
import re
from pathlib import Path
from uuid import uuid4

import pytest

from app.models.system import Alert
from app.services.alerts import deliver, group, severity
from app.services.platform import access_alerts, connect_tables, cost_alerts, privacy_alerts

ROOT = Path(__file__).resolve().parents[3]


def _raised_in_code():
    """The kinds as the calls spell them. Those that come from a constant or a variable are not all found."""
    found = set()
    for folder, ending in (("control-plane/app/services", ".py"), ("transform-worker", ".py"), ("platform-go", ".go"), ("cdc-sink-go", ".go")):
        for path in (ROOT / folder).rglob("*" + ending):
            if "test" in path.name:
                continue
            text = path.read_text()
            found |= set(re.findall(r'(?:alert|raise|_tell)\((?:ctx, )?"([a-z_]+)", "(?:info|warning|critical)"', text))
            found |= set(re.findall(r'"alert_type": "([a-z_]+)"', text))
            if "raise_alert" in text:
                found |= set(re.findall(r'kind="([a-z_]+)"', text))
    return found


def test_every_kind_of_alert_is_in_the_written_rule():
    found = _raised_in_code()
    assert len(found) >= 20 and found - set(severity.KINDS) == set()


@pytest.fixture
def world(make_channel, sample_connection, sample_tenant, db_session, sent):
    """A customer with a sub-tenant that has a channel. Gives what a tick sends."""
    bank = uuid4()
    make_channel(bank_id=bank)
    sample_connection.bank_id = bank
    db_session.commit()

    def tick():
        db_session.commit()
        for step in (group.run, deliver.queue_new, deliver.send_due):
            step(db_session)
        out = [(note["title"], note["severity"]) for _, note in sent]
        sent.clear()
        return out
    return bank, sample_connection, tick


def test_alerts_of_every_module_are_sent_once_with_the_level_of_the_rule(world, db_session):
    bank, conn, tick = world
    raises = {
        "cost": lambda: cost_alerts.raise_alert(db_session, bank, "team:1", once=True, kind="cost_team_budget", severity="critical", title="budget", message="m"),
        "privacy": lambda: privacy_alerts.tell(db_session, bank_id=bank, kind="erasure_overdue", title="overdue", message="m", context={}),
        "proof": lambda: privacy_alerts.tell(db_session, bank_id=bank, kind="evidence_copy_failed", title="hash", message="m", context={}),
        "region": lambda: access_alerts.raise_(db_session, "residency_breach", "k", severity="critical", title="region", message="m", connection=conn),
        "unchecked": lambda: access_alerts.raise_(db_session, "residency_unchecked", "k", severity="critical", title="unchecked", message="m", bank_id=bank),
        "writer": lambda: connect_tables.alert(db_session, conn, "connect_rows_kept", "warning", "rows", "m"),
    }
    expected = {"cost": ("budget", "error"), "privacy": ("overdue", "critical"), "proof": ("hash", "error"),
                "region": ("region", "critical"), "unchecked": ("unchecked", "error"), "writer": ("rows", "error")}
    for name, run in raises.items():
        run()
        assert tick() == [expected[name]], name
        assert tick() == [], name
    assert db_session.query(Alert).filter(Alert.bank_id == bank).count() == len(raises)
