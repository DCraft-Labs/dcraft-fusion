"""From an alert to the people who are told, on a real PostgreSQL. Only the last step, the sending, is replaced."""
from uuid import uuid4

import pytest

from app.models.alerting import AlertEscalation, AlertNotificationLog, AlertRule
from app.services.alerts import defaults, deliver, escalate, group

from .conftest import ago

LAG = "replication_lag_seconds"


@pytest.fixture
def tick(db_session, sent):
    """One round of the service, without the rules."""
    def run():
        for step in (group.run, deliver.queue_new, deliver.queue_answers, escalate.run, deliver.send_due):
            step(db_session)
        out = [(kind, note.get("purpose", "raised"), note["title"]) for kind, note in sent]
        sent.clear()
        return sorted(out)
    return run


def test_fifty_alerts_of_one_cause_are_one_message(tick, make_channel, make_alert, make_connection, db_session, sent):
    make_channel()
    connections = [make_connection("active", connection_name=f"c{i}").connection_id for i in range(5)]
    cause = make_alert("capture_stopped", 20, connection_id=connections[0])
    effects = [make_alert(k, 10, connection_id=c, alert_context={"metric": k}) for c in connections[1:] for k in ("capture_stopped", LAG)]
    group.run(db_session)
    deliver.queue_new(db_session)
    note = db_session.query(AlertNotificationLog).one().notification_content
    assert note["effects_total"] == len(effects) == 8 and note["severity"] == "critical"
    assert tick() == [("slack", "raised", "capture_stopped")]
    assert tick() == []
    cause.resolved, cause.resolved_at = True, ago(31)
    for one in effects[:-1]:
        one.resolved, one.resolved_at = True, ago(31)
    db_session.commit()
    assert tick() == [("slack", "raised", LAG)]  # what is left stands for itself again


def test_an_alert_that_waits_to_be_sent_is_held_back_once_its_cause_is_known(tick, make_channel, make_alert, sample_connection, db_session):
    make_channel()
    key = sample_connection.connection_id
    lag = make_alert(LAG, 5, connection_id=key)
    deliver.queue_new(db_session)
    make_alert("capture_stopped", 4, connection_id=key)
    assert tick() == [("slack", "raised", "capture_stopped")]
    row = db_session.query(AlertNotificationLog).filter_by(alert_id=lag.alert_id).one()
    assert (row.status, row.error_message) == ("skipped", deliver.EXPLAINED)


def step(db_session, channel, tenant, **fields):
    row = AlertEscalation(**{"escalation_name": "On call", "min_severity": "critical", "after_minutes": 15, "repeat_minutes": 30,
                             "channel_ids": [str(channel.channel_id)], "is_active": True, "active_since": ago(10_000),
                             "sub_tenant_id": tenant, **fields})
    db_session.add(row)
    db_session.commit()
    return row


def test_more_people_are_told_until_somebody_confirms(tick, make_channel, make_alert, sample_tenant, db_session, sent):
    first, chief = make_channel(), make_channel("teams", created_at=ago(0))  # the second one is not told at first
    step(db_session, chief, sample_tenant)
    young, old = make_alert(minutes=5, title="young"), make_alert(minutes=20, title="old")
    make_alert("sink_misfit", 60, title="only a warning")
    assert tick() == [("slack", "raised", "old"), ("slack", "raised", "only a warning"), ("slack", "raised", "young"), ("teams", "escalated", "old")]
    assert tick() == []
    told = db_session.query(AlertNotificationLog).filter_by(purpose="escalated").one()
    assert told.notification_content["escalation"] == "Nobody has confirmed this alert for 20 minutes."
    told.created_at = ago(31)
    db_session.commit()
    assert tick() == [("teams", "escalated", "old")]
    assert db_session.query(AlertNotificationLog.round).filter_by(purpose="escalated").order_by(AlertNotificationLog.round).all() == [(1,), (2,)]
    db_session.query(AlertNotificationLog).filter_by(purpose="escalated").update({"created_at": ago(31)})
    old.acknowledged, old.acknowledged_at = True, ago(0)
    db_session.commit()
    assert tick() == []


def test_a_waiting_escalation_is_dropped_when_somebody_confirmed(tick, make_channel, make_alert, sample_tenant, db_session):
    chief = make_channel("teams", created_at=ago(0))
    step(db_session, chief, sample_tenant)
    alert = make_alert(minutes=20)
    escalate.run(db_session)
    alert.acknowledged = True
    db_session.commit()
    assert tick() == []
    assert db_session.query(AlertNotificationLog).one().error_message == "Somebody confirmed the alert before."


@pytest.mark.parametrize("fields", [{"is_active": False}, {"active_since": ago(1)}, {"sub_tenant_id": uuid4()}, {"min_severity": "critical", "after_minutes": 60}])
def test_an_escalation_leaves_other_alerts_alone(tick, make_channel, make_alert, sample_tenant, db_session, fields):
    step(db_session, make_channel("teams", created_at=ago(0)), sample_tenant, **fields)
    make_alert(minutes=20)
    assert tick() == []


def test_pagerduty_hears_that_an_alert_was_confirmed_and_ended(tick, make_channel, make_alert, db_session):
    make_channel("pagerduty", rate_limit_per_hour=1)
    make_channel("slack")
    alert = make_alert(title="stopped")
    assert tick() == [("pagerduty", "raised", "stopped"), ("slack", "raised", "stopped")]
    alert.acknowledged = True
    db_session.commit()
    assert tick() == [("pagerduty", "confirmed", "stopped")]
    assert tick() == []
    alert.resolved, alert.resolved_at = True, ago(0)
    db_session.commit()
    assert tick() == [("pagerduty", "resolved", "stopped")]  # the limit of one an hour does not keep the incident open
    assert tick() == []


def test_an_alert_of_the_whole_customer_reaches_every_sub_tenant(tick, make_channel, make_alert):
    bank = uuid4()
    make_channel("slack", bank_id=bank, sub_tenant_id=uuid4())
    make_channel("teams", bank_id=bank, sub_tenant_id=None)
    make_channel("webhook", bank_id=uuid4(), sub_tenant_id=None)
    make_alert("cost_team_budget", bank_id=bank, sub_tenant_id=None, title="budget")
    assert tick() == [("slack", "raised", "budget"), ("teams", "raised", "budget")]


def test_the_first_rules_come_once_and_reach_every_channel(tick, make_channel, make_alert, sample_connection, sample_tenant, db_session):
    defaults.ensure(db_session)
    defaults.ensure(db_session)
    mine = db_session.query(AlertRule).filter_by(sub_tenant_id=sample_tenant)
    assert mine.count() == len(defaults.DEFAULTS)
    rule = mine.filter_by(default_key="lag").one()
    rule.is_deleted, rule.is_active = True, False
    db_session.commit()
    defaults.ensure(db_session)
    assert mine.count() == len(defaults.DEFAULTS)  # a deleted one does not come back
    make_channel()
    make_alert(LAG, connection_id=sample_connection.connection_id, alert_context={"rule_id": str(rule.rule_id)})
    assert tick() == [("slack", "raised", LAG)]
