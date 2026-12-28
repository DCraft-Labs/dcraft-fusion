"""Requests from files and from systems outside, and their deadlines."""
import json
from datetime import datetime, timedelta, timezone

import httpx
import pytest

from app.models.platform import ErasureRequest, Evidence, ModuleSetting
from app.models.system import Alert
from app.services.platform import privacy, privacy_laws, privacy_requests
from app.services.platform.privacy_models import RequestFacts
from app.utils import public_http


def test_deadline_of_each_law():
    at = lambda *d: datetime(*d, tzinfo=timezone.utc)  # noqa: E731
    assert privacy_laws.deadline({}, "gdpr", at(2027, 1, 31)) == at(2027, 2, 28)
    assert privacy_laws.deadline({}, "gdpr", at(2026, 12, 15)) == at(2027, 1, 15)
    assert privacy_laws.deadline({}, "ccpa", at(2027, 1, 1)) == at(2027, 2, 15)
    assert privacy_laws.deadline({"erasure_deadline_days": 10}, "own", at(2027, 1, 1)) == at(2027, 1, 11)
    assert privacy_laws.deadline({"deadlines": {"gdpr": {"days": 20}}}, "gdpr", at(2027, 1, 1)) == at(2027, 1, 21)
    for wrong in ({"days": 0}, {"days": "5"}, {"days": True}, 7, None):
        assert privacy_laws.deadline({"deadlines": {"ccpa": wrong}}, "ccpa", at(2027, 1, 1)) == at(2027, 2, 15)
    assert privacy_laws.default_law({"default_law": "x"}) == "own"


def test_law_of_a_request(db, api):
    made = api.asks("POST", "/privacy/erasures", json={"person": "ada@x.io", "reason": "asked", "law": "ccpa"})
    assert made.status_code == 201, made.text
    assert made.json()["law"] == "ccpa" and made.json()["origin"] == "console"
    days = datetime.fromisoformat(made.json()["deadline"].replace("Z", "+00:00")) - privacy.now()
    assert timedelta(days=44) < days <= timedelta(days=45)
    again = api.asks("POST", "/privacy/erasures", json={"person": " ADA@x.io", "reason": "asked"})
    assert again.status_code == 409 and "ada" not in again.text.lower()
    for body in ({"person": "bob@x.io", "reason": "for bob@x.io"}, {"person": "bob@x.io", "reason": "r", "law": "zz"}, {"person": "bob@x.io"}):
        wrong = api.asks("POST", "/privacy/erasures", json=body)
        assert wrong.status_code == 422 and "bob" not in wrong.text


def test_warnings_come_once(db, world):
    req = world.request("ada@x.io")
    assert privacy_requests.warn_due(db) == 0
    req.deadline = privacy.now() + timedelta(days=3)
    assert (privacy_requests.warn_due(db), privacy_requests.warn_due(db)) == (1, 0)
    req.deadline = privacy.now() - timedelta(minutes=1)
    assert (privacy_requests.warn_due(db), privacy_requests.warn_due(db)) == (1, 0)
    alerts = db.query(Alert).filter_by(bank_id=world.bank).all()
    assert sorted(a.alert_type for a in alerts) == ["erasure_deadline_near", "erasure_overdue"]
    assert "ada" not in " ".join(a.message + str(a.alert_context) for a in alerts)
    req.status, req.closed_at = "completed", privacy.now()
    assert privacy_requests.warn_due(db) == 0


CSV = "Person;reason;law;reference;other\nada@x.io;left;gdpr;T1;z\n ADA@X.io;;;;\n;;;;\nbob@x.io;about bob@x.io;;;\ncy@x.io;;mars;;\ndi@x.io;;;T5\neve@x.io;;;T6;\n"


def test_file_of_people(db, world, api):
    body = {"csv": "\ufeff" + CSV, "reason": "from the shop"}
    looked = api.asks("POST", "/privacy/erasures/upload", json=body)
    assert looked.status_code == 200, looked.text
    looked = looked.json()
    assert (looked["people"], looked["taken"], looked["saved"]) == (6, 2, False)
    assert [r["line"] for r in looked["refused"]] == [3, 5, 6, 7]
    assert db.query(ErasureRequest).filter_by(bank_id=world.bank).count() == 0
    saved = api.asks("POST", "/privacy/erasures/upload", json={**body, "save": True})
    assert saved.json()["taken"] == 2
    for name in ("ada", "bob", "eve"):
        assert name not in saved.text.lower()
    again = api.asks("POST", "/privacy/erasures/upload", json={**body, "save": True})
    assert again.status_code == 200, again.text
    again = again.json()
    assert again["taken"] == 0 and sum(r["already"] for r in again["refused"]) == 3
    ids = [r["erasure_request_id"] for r in saved.json()["requests"]]
    facts = db.get(RequestFacts, ids[0])
    assert (facts.law, facts.origin, facts.external_ref) == ("gdpr", "file", "T1")

    assert api.asks("POST", "/privacy/erasures/approve-many", json={"erasure_request_ids": ids}).json()["approved"] == []
    done = api.approves("POST", "/privacy/erasures/approve-many", json={"erasure_request_ids": ids}).json()
    assert sorted(done["approved"]) == sorted(ids)


@pytest.mark.parametrize("text,why", [("", "first line"), ("mail\na@x.io", "person"), ("person,person\na,b", "twice"), ("person\n", "no people"),
                                      ('person\n"a@x.io', "not valid CSV"), ("person\n" + "a\n" * 5001, "more than 5000")])
def test_files_that_are_refused(text, why):
    with pytest.raises(privacy_requests.Refused, match=why):
        privacy_requests.read_file(text.encode())


@pytest.fixture
def source(api, monkeypatch):
    got = []
    monkeypatch.setattr(public_http, "send_json", lambda url, body, **more: got.append((url, body, more["headers"])) or (got.reply, ""))
    class Got(list):
        reply = 200
    got = Got()
    made = api.approves("POST", "/privacy/intakes", json={"name": "OneTrust", "law": "gdpr", "callback_url": "https://hooks.example.com/x"}).json()
    return {**made, "got": got, "head": {"Authorization": f"Bearer {made['token']}"}}


def test_intake(db, world, api, source):
    send = lambda **body: api.asks("POST", "/public/erasures", json=body, headers=source["head"])  # noqa: E731
    first = send(person="ada@x.io", reference="case-1")
    assert first.status_code == 201 and first.json()["status"] == "received" and first.json()["reference"] == "case-1"
    assert send(person="Ada@x.io", reference="case-1").json()["request_id"] == first.json()["request_id"]
    assert send(person="bob@x.io", reference="case-1").status_code == 409
    assert send(person="ada@x.io", reference="case-2").status_code == 409
    for wrong in (send(person=["ada@x.io"]), send(person="ada@x.io", extra=1), send(person="ada@x.io", reason="ada@x.io left")):
        assert wrong.status_code == 422 and "ada" not in wrong.text
    assert api.asks("POST", "/public/erasures", json={"person": "x" * 30000}, headers=source["head"]).status_code == 413
    for head in ({}, {"Authorization": "Bearer pi_wrong"}, {"Authorization": source["token"]}):
        assert api.asks("POST", "/public/erasures", json={"person": "cy@x.io"}, headers=head).status_code == 401

    request_id = first.json()["request_id"]
    assert api.asks("GET", f"/public/erasures/{request_id}", headers=source["head"]).json()["status"] == "received"
    # Who made the token counts as the one who asked, so they cannot also approve.
    assert api.approves("POST", f"/privacy/erasures/{request_id}/approve").status_code == 409
    listed = api.asks("GET", "/privacy/intakes")
    assert source["token"] not in listed.text and source["callback_secret"] not in listed.text and listed.json()[0]["last_used_at"]
    assert "ada" not in " ".join(b for (b,) in db.query(Evidence.body).filter_by(chain_id=world.bank))

    other = api.approves("POST", "/privacy/intakes", json={"name": "Other"}).json()
    assert api.asks("GET", f"/public/erasures/{request_id}", headers={"Authorization": f"Bearer {other['token']}"}).status_code == 404
    api.approves("POST", f"/privacy/intakes/{source['privacy_intake_id']}/revoke")
    assert send(person="cy@x.io").status_code == 401


def test_intake_of_a_customer_without_the_module(db, world, api, source):
    db.query(ModuleSetting).filter_by(bank_id=world.bank, module="privacy").update({"enabled": False})
    assert api.asks("POST", "/public/erasures", json={"person": "ada@x.io"}, headers=source["head"]).status_code == 409


def test_answers_to_the_system_outside(db, world, api, source):
    made = api.asks("POST", "/public/erasures", json={"person": "ada@x.io", "reference": "case-1"}, headers=source["head"]).json()
    req, facts = db.get(ErasureRequest, made["request_id"]), db.get(RequestFacts, made["request_id"])
    assert privacy_requests.answer_due(db) == 0  # it knows this from the answer to its call
    req.status = "approved"
    db.flush()
    source["got"].reply = 500
    assert privacy_requests.answer_due(db) == 0 and "500" in facts.tell_error
    assert privacy_requests.answer_due(db) == 0 and len(source["got"]) == 1  # it waits before it tries again
    source["got"].reply = 200
    facts.tell_after = None
    db.flush()
    assert privacy_requests.answer_due(db) == 1 and privacy_requests.answer_due(db) == 0
    url, body, head = source["got"][-1]
    text = json.dumps(body, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    assert head["X-Signature"] == "sha256=" + privacy_requests.signature(source["callback_secret"], head["X-Timestamp"], text)
    assert body["status"] == "in_progress" and "ada" not in text
    req.status = "running"
    db.flush()
    assert privacy_requests.answer_due(db) == 0  # the same to them
    req.status, req.closed_at = "completed", privacy.now()
    db.flush()
    assert privacy_requests.answer_due(db) == 1 and source["got"][-1][1]["status"] == "completed"


def test_an_answer_that_never_arrives_raises_one_alert(db, world, api, source, monkeypatch):
    made = api.asks("POST", "/public/erasures", json={"person": "ada@x.io"}, headers=source["head"]).json()
    def broken(*_, **__):
        raise httpx.ConnectTimeout("x")
    monkeypatch.setattr(public_http, "send_json", broken)
    facts = db.get(RequestFacts, made["request_id"])
    db.get(ErasureRequest, made["request_id"]).status = "approved"
    for _ in range(privacy_requests.TRIES + 3):
        facts.tell_after = None
        db.flush()
        privacy_requests.answer_due(db)
    assert facts.tell_tries == privacy_requests.TRIES
    assert db.query(Alert).filter_by(bank_id=world.bank, alert_type="erasure_answer_failed").count() == 1


def test_one_part_that_fails_does_not_stop_the_others(db, world, monkeypatch):
    from app.services.platform import privacy_erasure, privacy_rounds
    monkeypatch.setattr(privacy_erasure, "advance_all", lambda db: 1 / 0)
    assert set(privacy_rounds.run(db)) >= {"warned", "answered", "ledger_copies"}
