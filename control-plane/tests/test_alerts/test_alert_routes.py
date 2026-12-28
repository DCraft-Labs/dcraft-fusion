"""The routes for alerts, escalation and table checks."""
from uuid import uuid4

import pytest

from app.models.auth import Permission, Role, User
from app.models.system import Alert
from app.models.table_watch import TableCheck
from app.services.alerts import deliver, group

from .conftest import ago

API = "/api/v1"


@pytest.fixture
def person(make_user, sample_tenant, db_session):
    headers = make_user(("read", "create", "update", "delete"), sample_tenant)
    user = db_session.query(User).filter_by(sub_tenant_id=sample_tenant).one()
    role = db_session.query(Role).join(Role.users).filter(User.user_id == user.user_id).one() if hasattr(Role, "users") else user.roles[0]
    for action in ("create", "update", "delete"):
        name = f"alerts:{action}"
        role.permissions.append(db_session.query(Permission).filter_by(permission_name=name).first()
                                or Permission(permission_name=name, display_name=name, resource="alerts", action=action))
    db_session.commit()
    return headers, user


def test_an_incident_shows_what_belongs_together_and_what_happened(client, person, make_alert, make_channel, sample_connection, db_session, sent):
    headers, user = person
    mine = {"bank_id": user.bank_id, "connection_id": sample_connection.connection_id}
    cause, effect = make_alert(minutes=20, **mine), make_alert("changes_waiting", 10, **mine)
    make_channel(bank_id=user.bank_id)
    for run in (group.run, deliver.queue_new, deliver.send_due):
        run(db_session)
    listed = client.get(f"{API}/alerts", headers=headers).json()["alerts"]
    assert {a["alert_id"]: (a["cause_alert_id"], a["explains"]) for a in listed} == {
        str(cause.alert_id): (None, 1), str(effect.alert_id): (str(cause.alert_id), 0)}
    assert client.post(f"{API}/alerts/{cause.alert_id}/acknowledge", json={"notes": "I look"}, headers=headers).status_code == 200
    found = client.get(f"{API}/alerts/{cause.alert_id}/incident", headers=headers).json()
    assert [e["kind"] for e in found["timeline"]] == ["raised", "joined", "sent", "confirmed"]
    assert [e["alert_id"] for e in found["effects"]] == [str(effect.alert_id)] and found["cause"] is None
    assert client.get(f"{API}/alerts/{effect.alert_id}/incident", headers=headers).json()["cause"]["alert_id"] == str(cause.alert_id)


def test_everybody_sees_what_concerns_the_whole_customer_and_nothing_of_others(client, person, make_alert):
    headers, user = person
    budget = make_alert("cost_team_budget", bank_id=user.bank_id, sub_tenant_id=None)
    make_alert("cost_team_budget", bank_id=uuid4(), sub_tenant_id=None)
    make_alert(bank_id=user.bank_id, sub_tenant_id=uuid4())
    make_alert(bank_id=user.bank_id, sub_tenant_id=None, connection_id=uuid4())
    assert [a["alert_id"] for a in client.get(f"{API}/alerts", headers=headers).json()["alerts"]] == [str(budget.alert_id)]


def test_escalations_only_use_the_customers_own_channels(client, person, make_channel, stranger_headers):
    headers, user = person
    own, foreign = make_channel(bank_id=user.bank_id), make_channel(sub_tenant_id=uuid4())
    body = {"escalation_name": "On call", "min_severity": "error", "after_minutes": 10, "repeat_minutes": None}
    url = f"{API}/alerts/escalations"
    assert client.post(url, json={**body, "channel_ids": [str(foreign.channel_id)]}, headers=headers).status_code == 404
    assert client.post(url, json={**body, "channel_ids": []}, headers=headers).status_code == 422
    made = client.post(url, json={**body, "channel_ids": [str(own.channel_id)]}, headers=headers)
    assert made.status_code == 201, made.text
    one = f"{url}/{made.json()['escalation_id']}"
    assert client.get(url, headers=stranger_headers).json() == {"escalations": []}
    assert client.put(one, json={**body, "channel_ids": [str(own.channel_id)]}, headers=stranger_headers).status_code in (403, 404)
    assert client.put(one, json={**body, "after_minutes": 20, "channel_ids": [str(own.channel_id)]}, headers=headers).json()["after_minutes"] == 20
    assert client.delete(one, headers=headers).status_code == 204
    assert client.get(url, headers=headers).json() == {"escalations": []}


@pytest.mark.parametrize("kind, config, status", [
    ("pagerduty", {"integration_key": "a" * 32, "region": "eu"}, 201), ("pagerduty", {"integration_key": "short"}, 422),
    ("pagerduty", {"integration_key": "a" * 32, "region": "moon"}, 422), ("teams", {"webhook_url": "http://example.com/x"}, 422),
    ("teams", {"webhook_url": "https://example.com/workflows/1?sig=very-secret"}, 201)])
def test_keys_of_channels_are_checked_and_never_shown_again(client, person, kind, config, status):
    headers, _ = person
    made = client.post(f"{API}/alerts/channels", json={"channel_name": "x", "channel_type": kind, "config": config}, headers=headers)
    assert made.status_code == status, made.text
    if status == 201:
        assert "a" * 32 not in made.text and "very-secret" not in made.text and made.json()["config"]["host"]


def test_the_severity_rule_can_be_read(client, person):
    rule = client.get(f"{API}/alerts/severities", headers=person[0]).json()
    assert [level["level"] for level in rule["levels"]] == ["critical", "error", "warning", "info"] and len(rule["kinds"]) > 30


def test_table_checks_and_their_limits(client, admin_headers, stranger_headers, sample_connection, sample_stream, db_session):
    url = f"{API}/connections/{sample_connection.connection_id}/table-checks"
    sample_connection.initial_load_completed = True
    db_session.add(TableCheck(connection_id=sample_connection.connection_id, source_table="shop.users", copy_table="public.users",
                              behind_since=ago(20), row_count=600, rows_before=1000, updated_at=ago(1),
                              emptier={"email": {"before": 1, "now": 90, "since": ago(5).isoformat()}}))
    db_session.commit()
    found = client.get(url, headers=admin_headers).json()
    table = found["tables"][0]
    assert found["state"] == "on" and (table["is_behind"], table["lost_rows"], table["emptier"][0]["column"]) == (False, True, "email")
    assert client.put(f"{url}/limits", json={"behind_minutes": 10}, headers=admin_headers).status_code == 204
    assert client.put(f"{url}/limits", json={"source_table": "shop.users", "drop_percent": 50}, headers=admin_headers).status_code == 204
    table = client.get(url, headers=admin_headers).json()["tables"][0]
    assert (table["is_behind"], table["lost_rows"], table["behind_minutes"], table["set"]["behind_minutes"]) == (True, False, 10, None)
    for body, status in (({"source_table": "shop.nothing"}, 404), ({"time_column": "x"}, 422), ({"behind_minutes": 0}, 422)):
        assert client.put(f"{url}/limits", json=body, headers=admin_headers).status_code == status
    assert client.get(url, headers=stranger_headers).status_code == 404
    assert client.put(f"{url}/limits", json={"source_table": "shop.users", "is_watched": False}, headers=admin_headers).status_code == 204
    assert client.get(url, headers=admin_headers).json()["tables"][0]["is_watched"] is False


def test_severity_is_set_when_an_alert_is_stored(make_alert, db_session):
    alert = make_alert("erased_person_returned", severity="high")
    assert db_session.query(Alert.severity).filter_by(alert_id=alert.alert_id).scalar() == "error"
