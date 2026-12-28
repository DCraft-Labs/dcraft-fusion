"""Assessments of transfers: one person writes, another approves, and changes ask for a new look."""
import json
import uuid
from datetime import date, timedelta

import httpx
import pytest

from app.models.system import Alert
from app.models.governance import TransferAssessment
from app.models.platform import Evidence
from app.services.platform import residency_assessments as assessments
from .test_residency_register import connected, offline  # noqa: F401  (fixtures)

URL = "/residency/assessments"
NEXT_YEAR = (date.today() + timedelta(days=365)).isoformat()


@pytest.fixture
def second(server, world):
    """Another administrator, with a client."""
    from app.auth.jwt import create_access_token
    from app.models.auth import User

    user = User(username=f"second-{uuid.uuid4().hex[:6]}", email=f"{uuid.uuid4().hex}@example.com", password_hash="x", is_superuser=True, is_active=True)
    world.db.add(user)
    world.db.commit()
    client = httpx.Client(base_url=server + "/api/v1", timeout=30, headers={
        "Authorization": f"Bearer {create_access_token(user_id=user.user_id, username=user.username, is_superuser=True)}"})
    yield client
    client.close()
    world.db.rollback()
    world.db.delete(world.db.get(User, user.user_id))
    world.db.commit()


def at(world, region="us-east-1"):
    connection, place = world.places[region]
    return {"connection_id": connection, "place": place}


def answers(**other):
    return {**{k: f"answer to {k}" for k in (q[0] for q in assessments.QUESTIONS)}, **other}


def row(world, region="us-east-1"):
    out = world.api.get(URL)
    assert out.status_code == 200, out.text
    return next(r for r in out.json()["transfers"] if r["connection_id"] == str(world.places[region][0]))


def approved(world, second, **other):
    draft = world.api.put(URL, json={**at(world), "answers": answers(**other), "review_on": NEXT_YEAR}).json()["transfer_assessment_id"]
    assert world.api.post(f"{URL}/{draft}/ask").status_code == 200
    out = second.post(f"{URL}/{draft}/decision", json={"approve": True})
    assert out.status_code == 200, out.text
    return draft


def alert(world):
    assessments.look(world.db, None)
    return world.db.query(Alert).filter(Alert.alert_type == assessments.ALERT, Alert.resolved.is_(False)).first()


def test_the_form_starts_with_what_is_known(connected):
    connected.api.put("/residency/transfers", json={**at(connected), "purpose": "reports", "recipient": "Example Inc"})
    form = connected.api.get(f"{URL}/form", params=at(connected)).json()
    said = {q["key"]: q["answer"] for q in form["questions"]}
    assert (said["purpose"], said["recipient"], said["laws"], said["conclusion"]) == ("reports", "Example Inc", "", "")
    facts = form["facts"]
    assert (facts["from_countries"], facts["to_countries"], facts["personal_columns"]) == (["de"], ["us"], ["people.mail"])
    assert facts["keys"] and "not legal advice" in form["note"] and "lawyer" in form["note"]
    assert connected.api.get(f"{URL}/form", params={**at(connected), "place": "destination:other"}).status_code == 404


def test_two_people(connected, second):
    assert row(connected)["state"] == "none" and row(connected)["needed"]
    put = lambda **o: connected.api.put(URL, json={**at(connected), "answers": answers(), "review_on": NEXT_YEAR, **o})  # noqa: E731
    assert put(review_on=date.today().isoformat()).status_code == 422 and put(answers={"other": "x"}).status_code == 422
    draft = put(answers=answers(laws=" ")).json()["transfer_assessment_id"]
    early = connected.api.post(f"{URL}/{draft}/ask")
    assert early.status_code == 422 and "Can authorities there" in early.json()["detail"]
    assert put().json()["transfer_assessment_id"] == draft, "one draft"
    assert second.post(f"{URL}/{draft}/decision", json={"approve": True}).status_code == 409, "nobody asked yet"
    assert connected.api.post(f"{URL}/{draft}/ask").json()["state"] == "asked" and row(connected)["open"] == "asked"
    assert connected.api.post(f"{URL}/{draft}/decision", json={"approve": True}).status_code == 409, "not the one who wrote it"
    assert not connected.api.get(f"{URL}/form", params=at(connected)).json()["may_decide"]
    assert second.get(f"{URL}/form", params=at(connected)).json()["may_decide"]
    assert second.post(f"{URL}/{draft}/decision", json={"approve": False, "remark": "say more"}).json()["state"] == "draft"
    assert connected.api.get(f"{URL}/form", params=at(connected)).json()["remark"] == "say more"

    # Who wrote in it once cannot approve it, also when another person wrote last.
    assert second.put(URL, json={**at(connected), "answers": answers(), "review_on": NEXT_YEAR}).status_code == 200
    assert connected.api.post(f"{URL}/{draft}/ask").status_code == 200
    for client in (connected.api, second):
        assert client.post(f"{URL}/{draft}/decision", json={"approve": True}).status_code == 409


def test_approved_exported_and_replaced(connected, second):
    first = approved(connected, second, purpose="<script>alert(1)</script>")
    assert row(connected)["state"] == "approved" and row(connected)["review_on"] == NEXT_YEAR
    out = connected.api.get(f"{URL}/{first}/export")
    assert out.headers["content-disposition"].startswith("attachment") and "default-src 'none'" in out.headers["content-security-policy"]
    assert "<script" not in out.text and "&lt;script&gt;" in out.text and "people.mail" in out.text and "lawyer" in out.text and "Approved by" in out.text
    newer = approved(connected, second)
    connected.db.rollback()
    assert {str(a.transfer_assessment_id): a.state for a in connected.db.query(TransferAssessment)} == {first: "replaced", newer: "approved"}
    assert "Replaced by a newer one" in connected.api.get(f"{URL}/{first}/export").text
    log = [json.loads(e.body)["action"] for e in connected.db.query(Evidence).filter(Evidence.kind == "transfer_assessment").order_by(Evidence.seq)][-4:]
    assert log == ["asked", "approved", "asked", "approved"]


def test_a_change_needs_another_look(connected, second):
    draft = connected.api.put(URL, json={**at(connected), "answers": answers(), "review_on": NEXT_YEAR}).json()["transfer_assessment_id"]
    connected.api.post(f"{URL}/{draft}/ask")
    connected.tag("lake.people", id="personal")
    late = second.post(f"{URL}/{draft}/decision", json={"approve": True})
    assert late.status_code == 409 and "changed" in late.json()["detail"]
    connected.api.put(URL, json={**at(connected), "answers": answers(), "review_on": NEXT_YEAR})
    connected.api.post(f"{URL}/{draft}/ask")
    assert second.post(f"{URL}/{draft}/decision", json={"approve": True}).status_code == 200 and alert(connected) is None
    connected.tag("lake.people", id="none")
    assert row(connected)["state"] == "changed" and "changed" in alert(connected).message


def test_the_review_date_and_missing_ones(connected, second):
    draft = approved(connected, second)
    a = connected.db.get(TransferAssessment, uuid.UUID(draft))
    for days, state, severity in ((10, "soon", "warning"), (0, "overdue", "error")):
        a.review_on = date.today() + timedelta(days=days)
        connected.db.commit()
        assert row(connected)["state"] == state and alert(connected).severity == severity
    a.review_on = date.today() + timedelta(days=300)
    connected.db.commit()
    assert alert(connected) is None, "a missing one is no alert until somebody wants that"
    assert connected.api.put(f"{URL}/needed", json={"needed": True}).status_code == 204 and connected.api.get(URL).json()["alert_when_missing"]
    assert '"eu-west-1": there is none' in alert(connected).message
    connected.api.put(f"{URL}/needed", json={"needed": False})
    assert alert(connected) is None
