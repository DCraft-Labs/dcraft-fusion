"""Shared rewrites, tables left out because of a hold, places we cannot reach, and erasing everyone again."""
import json
import time
from datetime import timedelta

import pytest

from app.models.auth import User
from app.models.platform import ErasureRequest, LegalHold, PlatformJob, SuppressedPerson
from app.models.system import Alert
from app.services.platform import jobs, privacy, privacy_again, privacy_erasure, privacy_letters, privacy_requests, privacy_rounds, privacy_steps
from app.services.platform import privacy_suppress
from app.services.platform.privacy_models import SuppressionCheck


@pytest.fixture(autouse=True)
def quick(monkeypatch):
    monkeypatch.setattr(privacy_erasure, "ERASE_AFTER", timedelta(0))
    monkeypatch.setattr(privacy_letters, "sweep", lambda db, req, plan, person: plan.setdefault("letters", privacy_letters.new_totals()) is not None)


def seen(db, *conns):
    for conn in conns:
        privacy_suppress.list_for(db, conn, "test")
        db.query(SuppressionCheck).filter_by(connection_id=conn.connection_id).update({"checked_at": privacy.now()})
    db.expire_all()


@pytest.fixture
def lake(db, world):
    world.lake = world.destination("iceberg", {"catalog_type": "rest"})
    world.conn = world.connect(world.lake)
    world.other = world.connect(world.lake, table="Orders")
    world.person_key("mail")
    world.person_key("mail", ref="sales.orders")
    return world


def go(db, world, *requests):
    for req in requests:
        privacy_erasure.advance(db, req)
    seen(db, world.conn, world.other)
    for req in requests:
        privacy_erasure.advance(db, req)


def work(db, api, answer, ref=None):
    """Runs the next job as lakeops would. ``answer`` gets the people it was told and gives the result."""
    job = jobs.claim(db, worker="w", kinds=list(privacy_steps.JOBS), lease_seconds=60)
    if job is None:
        return None
    told = api.asks("GET", f"/internal/privacy/jobs/{job.job_id}/person", params={"attempt": job.attempts})
    result = answer(job, told)
    if isinstance(result, str):
        job.status, job.error, job.finished_at = "failed", result, privacy.now()
        db.flush()
    else:
        jobs.finish(db, job.job_id, worker="w", attempt=job.attempts, ok=True, result=result)
    return job


def test_requests_for_one_table_share_a_rewrite(db, lake, api):
    a, b, c = (lake.request(f"p{i}@x.io") for i in range(3))
    go(db, lake, a, b, c)
    queued = db.query(PlatformJob).filter_by(status="queued").all()
    assert len(queued) == 2 and all(len(j.payload["erasure_request_ids"]) == 3 for j in queued)  # two tables

    told = []
    def erased(job, answer):
        body = answer.json()
        told.append(sorted(p["person"] for p in body["people"]))
        assert body["person_key"] == "mail" and body["key_check"] == privacy.person_hash("key check")
        return {"rows_removed": 3, "requests": {p["erasure_request_id"]: i for i, p in enumerate(body["people"])}}
    while work(db, api, lambda j, r: erased(j, r) if j.kind == "erase" else {"found": 0, "requests": {i: 0 for i in j.payload["erasure_request_ids"]}}):
        for req in (a, b, c):
            privacy_erasure.advance(db, req)
    assert told == [["p0@x.io", "p1@x.io", "p2@x.io"]] * 2
    assert db.query(PlatformJob).filter_by(kind="verify_erase").count() == 2  # the checks are shared as well
    assert {a.status, b.status, c.status} == {"completed"}
    rows = sorted(sum(e["rows"] for e in r.plan["tables"].values()) for r in (a, b, c))
    assert rows == [0, 2, 4]  # each request has only its own rows
    made = api.asks("GET", f"/privacy/erasures/{a.erasure_request_id}/certificate").json()
    assert "requests" not in made["tables"][0]["check"]


def test_a_full_job_is_not_shared_further(db, lake, monkeypatch):
    monkeypatch.setattr(privacy_steps, "MOST_TOGETHER", 2)
    go(db, lake, *(lake.request(f"p{i}@x.io") for i in range(5)))
    sizes = [len(j.payload["erasure_request_ids"]) for j in db.query(PlatformJob).filter_by(table_ref="sales.people")]
    assert sorted(sizes) == [1, 2, 2]


def test_many_requests_take_turns(db, lake, monkeypatch):
    reqs = [lake.request(f"p{i}@x.io") for i in range(4)]
    monkeypatch.setattr(privacy_erasure, "advance", lambda db, req: visited.append(req) or time.sleep(0.05))
    visited = []
    for _ in range(4):
        assert privacy_erasure.advance_all(db, seconds=0.04) == 4  # time for one
    assert {r.erasure_request_id for r in visited} == {r.erasure_request_id for r in reqs}


def test_a_shared_job_that_fails_is_done_alone(db, lake, api):
    a, b = lake.request("a@x.io"), lake.request("b@x.io")
    go(db, lake, a, b)
    work(db, api, lambda j, r: "broken")
    for req in (a, b):
        privacy_erasure.advance(db, req)
        assert req.status == "running"
    alone = db.query(PlatformJob).filter(PlatformJob.status == "queued", PlatformJob.payload.has_key("alone")).all()
    assert sorted(j.payload["erasure_request_ids"][0] for j in alone) == sorted(str(r.erasure_request_id) for r in (a, b))
    while work(db, api, lambda j, r: "broken"):
        for req in (a, b):
            privacy_erasure.advance(db, req)
    assert (a.status, b.status) == ("failed", "failed")
    assert db.query(PlatformJob).count() == 6  # two shared ones, then one each for two tables


def test_a_hold_takes_one_person_out_of_a_shared_job(db, lake, api):
    a, b = lake.request("a@x.io"), lake.request("b@x.io")
    go(db, lake, a, b)
    lake.add(LegalHold(bank_id=lake.bank, reason="court", person_hash=b.person_hash, requested_by=lake.user, starts_at=privacy.now()))
    def answer(job, told):
        people = told.json()["people"]
        assert [p["person"] for p in people] == ["a@x.io"]
        return {"found": 0, "rows_removed": 1, "requests": {p["erasure_request_id"]: 1 for p in people}}
    for _ in range(4):
        work(db, api, answer)
        privacy_erasure.advance(db, a)
        privacy_erasure.advance(db, b)
    assert (a.status, b.status) == ("completed", "blocked_by_hold")


def test_a_table_under_a_hold_can_be_left_out(db, lake, api):
    req = lake.request("a@x.io")
    lake.add(LegalHold(bank_id=lake.bank, reason="court case 7", table_ref="sales.orders", requested_by=lake.user, starts_at=privacy.now()))
    go(db, lake, req)
    assert req.status == "blocked_by_hold"
    path = f"/privacy/erasures/{req.erasure_request_id}"
    assert api.approves("GET", path + "/holds").json()["tables"] == ["sales.orders"]
    assert api.asks("POST", path + "/leave-out", json={"table_refs": ["sales.orders"]}).status_code == 409  # who asked cannot decide
    assert api.approves("POST", path + "/leave-out", json={"table_refs": ["sales.people"]}).status_code == 409  # no hold there
    assert api.approves("POST", path + "/leave-out", json={"table_refs": ["Sales.Orders"]}).json() == {"left_out": ["sales.orders"]}
    go(db, lake, req)
    assert {r for (r,) in db.query(SuppressedPerson.table_ref).filter_by(bank_id=lake.bank)} == {"sales.people"}  # its data must go on arriving
    while work(db, api, lambda j, r: {"found": 0, "rows_removed": 1, "requests": {str(req.erasure_request_id): 1}}):
        privacy_erasure.advance(db, req)
    assert req.status == "completed" and [e["table_ref"] for e in req.plan["tables"].values()] == ["sales.people"]
    made = api.asks("GET", path + "/certificate").json()
    assert made["left_out"][0]["table_ref"] == "sales.orders" and "court" not in json.dumps(made)
    assert api.asks("POST", "/public/certificates/check", json=made).json()["valid"]
    made["left_out"] = []
    assert not api.asks("POST", "/public/certificates/check", json=made).json()["valid"]

    hold = db.query(LegalHold).filter_by(bank_id=lake.bank).one()
    api.asks("POST", f"/privacy/holds/{hold.legal_hold_id}/request-release")
    assert api.approves("POST", f"/privacy/holds/{hold.legal_hold_id}/release").json()["left_out_of"] == [str(req.erasure_request_id)]


def test_a_hold_that_comes_later_and_is_left_out(db, lake, api):
    req = lake.request("a@x.io")
    go(db, lake, req)
    lake.add(LegalHold(bank_id=lake.bank, reason="r", table_ref="sales.orders", requested_by=lake.user, starts_at=privacy.now()))
    while work(db, api, lambda j, r: "locked"):
        privacy_erasure.advance(db, req)
    assert req.status == "blocked_by_hold"
    assert db.query(SuppressedPerson).filter_by(table_ref="sales.orders", released_at=None).count() == 1
    api.approves("POST", f"/privacy/erasures/{req.erasure_request_id}/leave-out", json={"table_refs": ["sales.orders"]})
    go(db, lake, req)
    assert db.query(SuppressedPerson).filter_by(table_ref="sales.orders", released_at=None).count() == 0
    while work(db, api, lambda j, r: {"found": 0, "rows_removed": 1, "requests": {str(req.erasure_request_id): 1}}):
        privacy_erasure.advance(db, req)
    assert req.status == "completed"


def user(world, user_id, name):
    return world.add(User(user_id=user_id, username=f"{name}-{user_id}", email=f"{user_id}@example.test", password_hash="x", bank_id=world.bank))


def test_places_are_confirmed_by_people(db, lake, api):
    user(lake, lake.user, "olga")
    place = {"name": "Nightly backups", "kind": "backup", "how": "Kept 30 days", "responsible_id": str(lake.user)}
    made = api.approves("POST", "/privacy/places", json=place)
    assert made.status_code == 201, made.text
    assert api.approves("POST", "/privacy/places", json={**place, "responsible_id": str(lake.approver)}).status_code == 422  # not a user here
    api.approves("POST", "/privacy/places", json={**place, "name": "Topic orders", "kind": "topic"})
    req = lake.request("secret@x.io")
    go(db, lake, req)
    while work(db, api, lambda j, r: {"found": 0, "rows_removed": 0, "requests": {str(req.erasure_request_id): 0}}):
        privacy_erasure.advance(db, req)
    assert req.status == "completed"
    todo = api.asks("GET", "/privacy/confirmations", params={"only_open": True}).json()
    assert [t["name"] for t in todo] == ["Nightly backups", "Topic orders"] and all(t["mine"] for t in todo)
    path = f"/privacy/confirmations/{todo[0]['privacy_confirmation_id']}"
    assert api.approves("POST", path, json={"outcome": "removed"}).status_code == 403
    assert api.asks("POST", path, json={"outcome": "expires"}).status_code == 422
    refused = api.asks("POST", path, json={"outcome": "removed", "note": "deleted (Secret@x.io)"})
    assert refused.status_code == 422 and "secret" not in refused.text.lower()
    assert api.asks("POST", path, json={"outcome": "expires", "note": "on 24 January 2027"}).status_code == 200
    assert api.asks("POST", path, json={"outcome": "removed"}).status_code == 409

    places = api.asks("GET", f"/privacy/erasures/{req.erasure_request_id}/certificate").json()["places_we_cannot_reach"]["places"]
    assert places[0]["state"].startswith("confirmed by olga") and places[1]["state"] == "open"
    listed = api.asks("GET", "/privacy/erasures").json()[0]
    assert (listed["places"], listed["places_open"]) == (2, 1)
    req.deadline = privacy.now() + timedelta(days=1)
    db.flush()
    assert privacy_requests.warn_due(db) == 1
    assert "1 place(s)" in db.query(Alert).filter_by(alert_type="erasure_deadline_near").one().message


def test_erase_everyone_again(db, lake, api):
    gone = [privacy.person_hash(f"p{i}@x.io") for i in range(3)]
    assert api.asks("POST", "/privacy/erase-again", json={"reason": "restore", "table_ref": "sales.people"}).status_code == 409  # nobody yet
    for h in gone:
        lake.add(SuppressedPerson(bank_id=lake.bank, connection_id=lake.conn.connection_id, table_ref="sales.people", person_hash=h))
    lake.add(LegalHold(bank_id=lake.bank, reason="r", person_hash=gone[2], requested_by=lake.user, starts_at=privacy.now()))
    for wrong in ({}, {"table_ref": "sales.people", "connection_id": str(lake.conn.connection_id)}):
        assert api.asks("POST", "/privacy/erase-again", json={"reason": "restore", **wrong}).status_code == 422
    made = api.asks("POST", "/privacy/erase-again", json={"reason": "restore", "connection_id": str(lake.conn.connection_id)})
    path = f"/privacy/erase-again/{made.json()['erase_again_run_id']}"
    assert api.asks("POST", path + "/approve").status_code == 409
    assert api.approves("POST", path + "/approve").json()["status"] == "approved"
    seen(db, lake.conn)
    privacy_again.advance_all(db)
    assert db.query(PlatformJob).count() == 0  # the writer has to load the list after the run was approved
    seen(db, lake.conn)
    privacy_again.advance_all(db)

    def answer(job, told):
        people = told.json()["people"]
        assert sorted(p["person_hash"] for p in people) == sorted(gone[:2]) and not any("person" in p for p in people)
        return {"found": 0, "rows_removed": 5, "requests": {people[0]["erasure_request_id"]: 5}}
    while work(db, api, answer):
        privacy_rounds.run(db)
    run = api.asks("GET", "/privacy/erase-again").json()[0]
    assert run["status"] == "completed", run
    assert [(t["table_ref"], t["people"], t["protected"], t["rows"], t["status"]) for t in run["tables"]] == [("sales.people", 2, 1, 5, "verified")]


def test_erase_again_waits_for_every_writer(db, lake, api, monkeypatch):
    lake.add(SuppressedPerson(bank_id=lake.bank, connection_id=lake.conn.connection_id, table_ref="sales.people", person_hash=privacy.person_hash("a")))
    made = api.asks("POST", "/privacy/erase-again", json={"reason": "restore", "table_ref": "sales.people"}).json()
    api.approves("POST", f"/privacy/erase-again/{made['erase_again_run_id']}/approve")
    monkeypatch.setattr(privacy_again, "PATIENCE", timedelta(0))
    privacy_again.advance_all(db)
    run = api.asks("GET", "/privacy/erase-again").json()[0]
    assert run["status"] == "failed" and str(lake.conn.connection_id) in run["failed_because"]
    assert db.query(Alert).filter_by(alert_type="erase_again_failed").count() == 1


def test_the_comparison_knows_which_rows_are_deleted_by_age(monkeypatch):
    import sys
    import types

    import app.services.platform as package
    from app.services.platform import privacy_proof
    lake = types.ModuleType("app.services.platform.upkeep_retention")
    lake.limits = lambda db, bank: {"sales.people": {"time_column": "at", "days": 30, "before": "2026-01-10T00:00:00+00:00"}}
    monkeypatch.setitem(sys.modules, lake.__name__, lake)
    monkeypatch.setattr(package, "upkeep_retention", lake, raising=False)
    assert privacy_proof._retention(None, None, "sales.people") == {"time_column": "at", "leave_out_before": "2026-01-12T00:00:00+00:00"}
    assert privacy_proof._retention(None, None, "sales.orders") is None
