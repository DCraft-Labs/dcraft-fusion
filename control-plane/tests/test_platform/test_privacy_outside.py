"""Erasing in systems that are not ours: the setup of a place, the steps of a task, and what the certificate says."""
import json
import uuid
from datetime import timedelta

import pytest
from sqlalchemy import text

from app.models.auth import User
from app.models.platform import Evidence, LegalHold, PlatformJob
from app.models.source_destination import Source
from app.models.system import Alert
from app.services.platform import jobs, privacy, privacy_certificate, privacy_erasure, privacy_outside, privacy_requests, privacy_sign, privacy_webhook
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace, RequestFacts
from app.utils import public_http
from app.utils.crypto import encrypt_secret

PERSON = "Erased.Person@example.test"
SECRET = "canary-of-the-delete-login"


@pytest.fixture
def lake(world, api):
    conn = world.connect(world.destination("iceberg"))
    world.columns(conn, "id", "mail")
    world.person_key("mail")
    source = world.db.get(Source, conn.source_id)
    source.connector_definition_id, source.password_encrypted, source.username = world.kind("postgresql", "source"), encrypt_secret("canary-of-the-source"), "reader"
    for who, name in ((world.user, "asker"), (world.approver, "owner")):
        world.add(User(user_id=who, username=f"{name}-{who}", email=f"{who}@example.test", password_hash="x", bank_id=world.bank))
    world.db.commit()
    return conn


def place(api, world, way, **setup):
    made = api.approves("POST", "/privacy/places", json={"name": f"the {way}", "kind": "other", "how": "Delete them", "responsible_id": str(world.approver)})
    assert made.status_code == 201, made.text
    out = api.approves("PUT", f"/privacy/places/{made.json()['privacy_place_id']}/setup", json={"way": way, **setup})
    return made.json()["privacy_place_id"], out


def start(world):
    req = world.request(PERSON)
    req.status = "approved"
    world.db.flush()
    privacy_erasure.advance(world.db, req)
    world.db.commit()
    return req


def work(world, kind, result=None, error=None):
    """A worker does the next job. ``error`` is final."""
    job = jobs.claim(world.db, worker="w", kinds=[kind], lease_seconds=60)
    assert job is not None, f"no {kind} is waiting"
    jobs.finish(world.db, job.job_id, worker="w", attempt=job.attempts, ok=error is None, result=result, error=error, retry=False)
    world.db.commit()


def part(name, rows, effect="delete", **more):
    return {"name": name, "rows": rows, "how": "by the column mail", "effect": effect, **more}


def report(*parts, **more):
    return {"parts": list(parts), "left": sum(p["rows"] for p in parts), **more}


def round_(world, hours=0):
    if hours:
        world.db.execute(text("UPDATE privacy_confirmations SET next_at = next_at - make_interval(hours => :h)"), {"h": hours})
        world.db.commit()
    privacy_outside.advance_all(world.db)
    world.db.expire_all()


def task_of(world, req, name=None):
    query = world.db.query(PrivacyConfirmation).filter(PrivacyConfirmation.erasure_request_id == req.erasure_request_id)
    return (query.filter(PrivacyConfirmation.name == name) if name else query).one()


def said(world, req):
    return {p["place"]: p for p in privacy_certificate.build(world.db, req)["places"]["places"]}


def table(source, **more):
    return {"source_id": str(source), "username": "eraser", "password": SECRET, "items": [{"schema": "shop", "name": "customers", "column": "mail"}], **more}


def test_what_a_place_needs(api, world, lake):
    source = world.db.get(Source, lake.source_id)
    for way, setup, text_ in (
        ("database", table(source.source_id, username="Reader"), "account of its own"), ("database", table(source.source_id, password=None), "user name and password"),
        ("database", table(uuid.uuid4()), "does not exist"), ("database", table(source.source_id, items=[]), "at least one table"), ("kafka", table(source.source_id), "type Kafka"),
        ("redis", {"settings": {"host": "cache"}}, "at least one key"), ("redis", {"settings": {"host": "cache", "x": 1}}, "unknown settings"),
        ("feast", {"settings": {"host": "cache"}, "items": [{"name": "id"}]}, "project"), ("webhook", {"url": "http://hooks.example.com"}, "https"),
        ("webhook", {"url": "https://127.0.0.1/x"}, "private network"),
    ):
        _, out = place(api, world, way, **setup)
        assert out.status_code == 422 and text_ in out.json()["detail"], (way, out.text)
    place_id, out = place(api, world, "database", **table(source.source_id))
    assert out.status_code == 200 and out.json()["state"] == "checking" and SECRET not in out.text and out.json()["has_login"]
    assert SECRET not in api.asks("GET", "/privacy/places").text
    row = world.db.get(PrivacyPlace, uuid.UUID(place_id))
    assert SECRET not in json.dumps(row.setup) and SECRET not in row.login_encrypted and row.kind == "source"
    work(world, "place_check", error="this account may not do everything")
    round_(world)
    shown = next(p for p in api.asks("GET", "/privacy/places").json() if p["privacy_place_id"] == place_id)
    assert shown["state"] == "failed" and "may not" in shown["reason"]
    # The login stays when only a table is added, but never goes to another server.
    assert api.approves("PUT", f"/privacy/places/{place_id}/setup", json={"way": "database", **table(source.source_id, password=None)}).status_code == 200
    source.host = "elsewhere.example.test"
    world.db.commit()
    assert api.approves("PUT", f"/privacy/places/{place_id}/setup", json={"way": "database", **table(source.source_id, password=None)}).status_code == 422
    job = jobs.claim(world.db, worker="w", kinds=["place_check"], lease_seconds=60)
    refused = api.asks("GET", f"/internal/privacy/jobs/{job.job_id}/place", params={"attempt": job.attempts})
    assert refused.status_code == 410 and "Enter the login of this place again" in refused.json()["detail"] and SECRET not in refused.text


def test_rows_go_only_after_a_second_person(api, world, lake):
    place(api, world, "database", **table(lake.source_id))
    req = start(world)
    row = task_of(world, req)
    assert row.state == "look" and world.db.get(RequestFacts, req.erasure_request_id).person_for_places
    round_(world)
    job = jobs.claim(world.db, worker="w", kinds=["place_look"], lease_seconds=60)
    at = f"/internal/privacy/jobs/{job.job_id}"
    told = api.asks("GET", f"{at}/place", params={"attempt": 1}).json()
    assert told["login"]["username"] == "eraser" and told["login"]["password"] == SECRET and told["items"][0]["name"] == "customers"
    assert api.asks("GET", f"{at}/person", params={"attempt": 1}).json()["people"][0]["person"] == PERSON
    jobs.finish(world.db, job.job_id, worker="w", attempt=1, ok=True, result=report(part("shop.customers", 1), part("shop.orders", 4, "cascade")))
    world.db.commit()
    round_(world)
    row = task_of(world, req)
    assert row.state == "to_approve" and world.db.query(Alert).filter(Alert.alert_type == "erasure_place_approval").count() == 1
    shown = api.asks("GET", "/privacy/confirmations").json()[0]
    assert [p["rows"] for p in shown["parts"]] == [1, 4]
    path = f"/privacy/confirmations/{row.privacy_confirmation_id}/approve"
    assert api.asks("POST", path, json={"looked_at": shown["looked_at"]}).status_code in (403, 409), "who asked must not approve"
    assert api.approves("POST", path, json={"looked_at": "before"}).status_code == 409
    round_(world)
    assert jobs.claim(world.db, worker="w", kinds=["place_erase"], lease_seconds=60) is None
    assert api.approves("POST", path, json={"looked_at": shown["looked_at"]}).status_code == 200
    round_(world)
    job = jobs.claim(world.db, worker="w", kinds=["place_erase"], lease_seconds=60)
    told = api.asks("GET", f"/internal/privacy/jobs/{job.job_id}/place", params={"attempt": 1}).json()
    assert told["approved"] == {"shop.customers, by the column mail": 1, "shop.orders, by the column mail": 4}
    # More rows than approved: the worker does nothing and asks again.
    jobs.finish(world.db, job.job_id, worker="w", attempt=1, ok=True, result=report(part("shop.customers", 2), blocked="Since the approval …"))
    world.db.commit()
    round_(world)
    row = task_of(world, req)
    assert row.state == "to_approve" and row.approved_by is None and "Since" in row.error
    assert said(world, req)["the database"]["state"] == "waiting"
    assert api.approves("POST", path, json={"looked_at": row.facts["looked_at"]}).status_code == 200
    round_(world)
    work(world, "place_erase", {**report(part("shop.customers", 2)), "left": 0})
    round_(world)
    round_(world)
    work(world, "place_look", report(part("shop.customers", 0)))
    round_(world)
    row = task_of(world, req)
    assert row.state == "done" and row.outcome == "removed" and world.db.get(RequestFacts, req.erasure_request_id).person_for_places is None
    found = said(world, req)["the database"]
    assert found["state"] == "erased" and "looked again" in found["how_we_know"] and found["what"][0]["rows"] == 2 and found["approved_by"]
    ledger = " ".join(b for (b,) in world.db.query(Evidence.body))
    assert PERSON.lower() not in ledger.lower() and SECRET not in ledger


def test_a_hold_stops_everything_outside(api, world, lake):
    place(api, world, "redis", settings={"host": "cache.example.test"}, items=[{"type": "set", "name": "active"}])
    req = start(world)
    hold = world.add(LegalHold(bank_id=world.bank, table_ref="sales.people", reason="r", requested_by=world.user, starts_at=privacy.now()))
    world.db.commit()
    round_(world)
    assert task_of(world, req).state == "held" and world.db.query(PlatformJob).filter(PlatformJob.kind == "place_look").count() == 0
    hold.released_at = privacy.now()
    world.db.commit()
    round_(world, hours=2)
    assert task_of(world, req).state == "looking"


def test_a_cache_is_looked_at_again_after_the_source(api, world, lake):
    place(api, world, "database", **table(lake.source_id))
    place(api, world, "redis", settings={"host": "cache.example.test"}, items=[{"type": "set", "name": "active"}])
    req = start(world)
    round_(world)
    for _ in range(2):  # both look, in any order
        job = jobs.claim(world.db, worker="w", kinds=["place_look"], lease_seconds=60)
        jobs.finish(world.db, job.job_id, worker="w", attempt=1, ok=True, result=report(part("x", 1)))
        world.db.commit()
    round_(world)
    round_(world)
    work(world, "place_erase", report(part("active", 1)))
    round_(world)
    round_(world)
    work(world, "place_look", report(part("active", 0)))
    round_(world)
    cache, source = task_of(world, req, "the redis"), task_of(world, req, "the database")
    assert cache.outcome == "removed" and source.state == "to_approve" and world.db.get(RequestFacts, req.erasure_request_id).person_for_places
    privacy_outside.done(world.db, req, source, "removed", checked=True)
    world.db.commit()
    assert task_of(world, req, "the redis").state == "look", "the source may have filled it again meanwhile"
    round_(world)
    work(world, "place_look", report(part("active", 0)))
    round_(world)
    assert task_of(world, req, "the redis").outcome == "removed" and world.db.get(RequestFacts, req.erasure_request_id).person_for_places is None


def test_topics(api, world, lake):
    # The kind of the source is not looked at by the steps, so an ordinary source stands in for Kafka here.
    place_id, _ = place(api, world, "redis", settings={"host": "cache.example.test"}, items=[{"type": "set", "name": "x"}])
    world.db.execute(text("UPDATE privacy_places SET way = 'kafka', name = 'topics'"))
    world.db.commit()
    req = start(world)
    day = (privacy.now() + timedelta(days=7)).replace(microsecond=0)
    timed = part("orders", 3, "expires", until=day.isoformat().replace("+00:00", "Z"))
    round_(world)
    work(world, "place_look", report(timed, part("people", 1, "tombstone")))
    round_(world)
    round_(world)
    work(world, "place_erase", report(timed, part("people", 1, "tombstone"), notes=["people: 1 tombstone(s) written"]))
    round_(world)
    row = task_of(world, req)
    assert row.state == "waiting" and row.next_at > privacy.now() + timedelta(hours=20)
    shown = said(world, req)["topics"]
    assert shown["state"] == "waiting" and shown["gone_by"].startswith(f"{day:%Y-%m-%d}")
    # A day later the date must not have moved, although the worker counts from now.
    round_(world, hours=30)
    later = {**timed, "until": (day + timedelta(days=1)).isoformat().replace("+00:00", "Z")}
    work(world, "place_look", report(later, part("people", 0, "none")))
    round_(world)
    assert said(world, req)["topics"]["gone_by"].startswith(f"{day:%Y-%m-%d}")
    round_(world, hours=30)
    work(world, "place_look", report(part("orders", 0, "none"), part("people", 0, "none")))
    round_(world)
    assert said(world, req)["topics"]["state"] == "erased"


def test_a_topic_without_a_limit_is_a_finding(api, world, lake):
    place(api, world, "redis", settings={"host": "cache.example.test"}, items=[{"type": "set", "name": "x"}])
    world.db.execute(text("UPDATE privacy_places SET way = 'kafka', name = 'topics'"))
    world.db.commit()
    req = start(world)
    round_(world)
    work(world, "place_look", report(part("log", 3, "none", stuck="log keeps its messages without a limit")))
    round_(world)
    row = task_of(world, req)
    assert row.state == "stuck" and "without a limit" in row.error and row.confirmed_at is None
    assert said(world, req)["topics"]["state"] == "not reachable" and world.db.query(Alert).filter(Alert.alert_type == "erasure_place_stuck").count() == 1
    round_(world, hours=30)
    work(world, "place_look", report(part("log", 3, "none", stuck="log keeps its messages without a limit")))
    round_(world)
    assert world.db.query(Alert).filter(Alert.alert_type == "erasure_place_stuck").count() == 1, "told once"


def test_a_signed_task_for_the_owner(api, world, lake):
    place(api, world, "task", **table(lake.source_id, username=None, password=None))
    req = start(world)
    row = task_of(world, req)
    path = f"/privacy/confirmations/{row.privacy_confirmation_id}"
    document = api.approves("GET", f"{path}/task")
    assert document.status_code == 200 and PERSON.lower() not in document.text.lower() and document.json()["tables"][0] == {"table": "shop.customers", "find_the_person_by": "mail"}
    assert privacy_sign.check(world.db, document.json())["valid"]
    assert not privacy_sign.check(world.db, {**document.json(), "due": "later"})["valid"]
    assert api.asks("POST", f"{path}/is-it", json={"person": PERSON}).status_code == 403
    assert api.approves("POST", f"{path}/is-it", json={"person": PERSON.upper()}).json() == {"same": True}
    assert api.approves("POST", f"{path}/is-it", json={"person": "other@example.test"}).json() == {"same": False}
    assert api.approves("POST", path, json={"outcome": "removed"}).status_code == 200
    assert task_of(world, req).confirmed_at is None, "we look first"
    round_(world)
    job = jobs.claim(world.db, worker="w", kinds=["place_look"], lease_seconds=60)
    told = api.asks("GET", f"/internal/privacy/jobs/{job.job_id}/place", params={"attempt": 1}).json()
    assert told["read_only"] and told["login"]["username"] != "eraser"
    jobs.finish(world.db, job.job_id, worker="w", attempt=1, ok=True, result=report(part("shop.customers", 2)))
    world.db.commit()
    round_(world)
    row = task_of(world, req)
    assert row.state == "open" and "still there" in row.error and row.confirmed_by is None
    assert api.approves("POST", path, json={"outcome": "removed"}).status_code == 200
    round_(world)
    work(world, "place_look", report(part("shop.customers", 0)))
    round_(world)
    found = said(world, req)["the task"]
    assert found["state"] == "erased" and "looked again" in found["how_we_know"]


@pytest.fixture
def system(monkeypatch):
    """Another system behind a webhook."""
    calls, answers = [], []

    def send_json(url, body, method="POST", timeout=10.0, headers=None):
        calls.append((url, body, headers))
        got = answers.pop(0)
        if isinstance(got, Exception):
            raise got
        return got

    monkeypatch.setattr(public_http, "send_json", send_json)
    return calls, answers


def test_webhook(api, world, lake, system):
    calls, answers = system
    place_id, out = place(api, world, "webhook", url="https://crm.example.com/erase", deadline_days=5)
    secret = out.json()["secret"]
    assert secret.startswith("wh_") and secret not in api.approves("GET", f"/privacy/places/{place_id}/setup").text
    req = start(world)
    row = task_of(world, req)
    assert row.due_at < privacy.now() + timedelta(days=5, minutes=1)
    answers += [(500, "broken"), (200, "ok")]
    round_(world)
    row = task_of(world, req)
    assert row.state == "send" and "500" in row.error
    round_(world, hours=1)
    url, body, headers = calls[-1]
    assert body["person"] == PERSON and body["type"] == "erase_person"
    assert headers["X-Signature"] == "sha256=" + privacy_requests.signature(secret, headers["X-Timestamp"], json.dumps(body, sort_keys=True, separators=(",", ":"), ensure_ascii=False))
    assert task_of(world, req).state == "waiting", "a plain 200 is not a proof"

    def answer(body, key=secret, stamp=None):
        raw, stamp = json.dumps(body), stamp or str(int(privacy.now().timestamp()))
        return api.asks("POST", f"/public/erasure-answers/{row.privacy_confirmation_id}", content=raw,
                        headers={"X-Timestamp": stamp, "X-Signature": "sha256=" + privacy_requests.signature(key, stamp, raw)})

    assert answer({"status": "erased", "proof": "x"}, key="wrong").status_code == 401
    assert answer({"status": "erased", "proof": "x"}, stamp="1700000000").status_code == 401
    assert answer({"status": "gone"}).status_code == 422
    assert answer({"status": "erased"}).json() == {"state": "stuck"}, "no proof"
    assert answer({"status": "erased", "proof": {"deleted": 3, "mail": PERSON}}).json() == {"state": "done"}
    found = said(world, req)["the webhook"]
    assert found["state"] == "erased" and "not checked" in found["how_we_know"] and "left out" in found["proof"]["text"] and len(found["proof"]["sha256"]) == 64
    assert answer({"status": "failed"}).json() == {"state": "done"}, "a late answer changes nothing"
    assert PERSON.lower() not in json.dumps(task_of(world, req).facts).lower()


def test_late_and_given_up(api, world, lake, system):
    _, answers = system
    place(api, world, "webhook", url="https://crm.example.com/erase", deadline_days=1)
    req = start(world)
    answers += [(202, "")]
    round_(world)
    world.db.execute(text("UPDATE privacy_confirmations SET due_at = now() - interval '1 day'"))
    world.db.commit()
    round_(world)
    round_(world)
    late = world.db.query(Alert).filter(Alert.alert_type == "erasure_place_late").all()
    assert len(late) == 1 and late[0].severity == "critical"
    req.status, req.closed_at, req.deadline = "completed", privacy.now(), privacy.now() - timedelta(days=61)
    world.db.commit()
    round_(world)
    assert world.db.get(RequestFacts, req.erasure_request_id).person_for_places is None
    assert said(world, req)["the webhook"]["state"] == "not reachable" and "wiped" in task_of(world, req).error


def test_a_rejected_request_ends_its_tasks(api, world, lake):
    place(api, world, "redis", settings={"host": "cache.example.test"}, items=[{"type": "set", "name": "x"}])
    req = start(world)
    privacy_erasure.reject(world.db, req, world.approver, "user:x")
    world.db.commit()
    round_(world)
    assert task_of(world, req).state == "cancelled" and world.db.get(RequestFacts, req.erasure_request_id).person_for_places is None
