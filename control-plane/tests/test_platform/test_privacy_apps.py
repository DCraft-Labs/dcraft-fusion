"""Erasing in the applications of other vendors: the setup of a place and what each report of the worker leads to."""
import json
import uuid

from app.models.platform import Evidence, LegalHold, PlatformJob
from app.models.source_destination import Source
from app.models.system import Alert
from app.services.platform import jobs, privacy
from app.services.platform.privacy_models import PrivacyPlace
from tests.test_platform.test_privacy_outside import lake, place, round_, said, start, task_of, work  # noqa: F401 - lake is a fixture

KEY = "rk_canary-of-the-erasing-key"
IDS = ["cus_canary1", "cus_canary2"]


def part(name, rows, effect="delete", **more):
    return {"name": name, "rows": rows, "effect": effect, **more}


def report(*parts, seen=None, **more):
    return {"parts": list(parts), "left": sum(p["rows"] for p in parts), "keep": {"seen": seen or {}}, "notes": ["The vendor keeps invoices."], **more}


def looked(*ids):
    return report(part("customers", len(ids)), seen={"customers": list(ids)})


def told(api, world, kind):
    """What the worker is given for the next job of this kind, and the job."""
    job = jobs.claim(world.db, worker="w", kinds=[kind], lease_seconds=60)
    assert job is not None, f"no {kind} is waiting"
    out = api.asks("GET", f"/internal/privacy/jobs/{job.job_id}/place", params={"attempt": job.attempts})
    assert out.status_code == 200, out.text

    def finish(result):
        jobs.finish(world.db, job.job_id, worker="w", attempt=job.attempts, ok=True, result=result)
        world.db.commit()

    return out.json(), finish


def approve(api, world, req):
    round_(world)
    row = task_of(world, req)
    assert row.state == "to_approve", (row.state, row.error)
    path = f"/privacy/confirmations/{row.privacy_confirmation_id}/approve"
    assert api.asks("POST", path, json={"looked_at": row.facts["looked_at"]}).status_code in (403, 409), "who asked must not approve"
    done = api.approves("POST", path, json={"looked_at": row.facts["looked_at"]})
    assert done.status_code == 200, done.text
    assert IDS[0] not in done.text
    round_(world)


def to_erase(api, world, way="stripe", **setup):
    place(api, world, way, **{"password": KEY, **setup})
    req = start(world)
    round_(world)
    work(world, "place_look", looked(*IDS))
    approve(api, world, req)
    return req


def test_what_an_application_needs(api, world, lake):  # noqa: F811
    org = {"settings": {"org_id": "o-1"}, "password": "canary-admin-key"}
    crm = {"settings": {"url": "https://my.example.com", "client_id": "eraser"}, "password": "canary-client-secret", "items": [{"name": "Contact", "column": "Email"}]}
    for way, setup, text_ in (
        ("hubspot", {}, "token of a private app"), ("stripe", {"password": "sk_live_canary"}, "restricted key"),
        ("hubspot", {"password": "t", "settings": {"url": "x"}}, "unknown settings"), ("atlassian", {**org, "settings": {"org_id": "../x"}}, "id of an organisation"),
        ("atlassian", {"password": "k"}, "org_id"), ("salesforce", {**crm, "settings": {"url": "https://127.0.0.1", "client_id": "e"}}, "private network"),
        ("salesforce", {**crm, "items": [{"name": "Contact", "column": "Email = '' OR Name"}]}, "e-mail address"), ("salesforce", {**crm, "items": []}, "e-mail address"),
    ):
        _, out = place(api, world, way, **setup)
        assert out.status_code == 422 and text_ in out.json()["detail"], (way, out.text)
        assert str(setup.get("password") or "no password") not in out.text or len(setup.get("password", "")) < 3

    # The key a source reads with is never the one that erases.
    source = world.db.get(Source, lake.source_id)
    source.connector_definition_id, source.config = world.kind("stripe", "source"), {"connect": {"api_key": "rk_canary-of-the-source"}}
    world.db.commit()
    _, out = place(api, world, "stripe", password="rk_canary-of-the-source")
    assert out.status_code == 422 and "login of its own" in out.json()["detail"]

    place_id, out = place(api, world, "stripe", password=KEY, settings={"redaction": True})
    assert out.status_code == 200 and out.json()["state"] == "checking" and out.json()["has_login"] and KEY not in out.text
    row = world.db.get(PrivacyPlace, uuid.UUID(place_id))
    assert KEY not in json.dumps(row.setup) and KEY not in row.login_encrypted
    given, _ = told(api, world, "place_check")
    assert given["way"] == "stripe" and given["settings"] == {"redaction": True, "password": KEY}
    again = api.approves("POST", f"/privacy/places/{place_id}/check")
    assert again.status_code == 200, again.text
    # A switch can be changed without typing the key again, the address of the login cannot.
    assert api.approves("PUT", f"/privacy/places/{place_id}/setup", json={"way": "stripe", "settings": {"redaction": False}}).status_code == 200
    crm_id, out = place(api, world, "salesforce", **crm)
    assert out.status_code == 200, out.text
    moved = {**crm, "password": None, "settings": {"url": "https://other.example.com", "client_id": "eraser"}}
    assert api.approves("PUT", f"/privacy/places/{crm_id}/setup", json={"way": "salesforce", **moved}).status_code == 422


def test_records_go_only_after_a_second_person(api, world, lake):  # noqa: F811
    req = to_erase(api, world)
    assert world.db.query(Alert).filter(Alert.alert_type == "erasure_place_approval").one().title.startswith("Records in an application")
    given, finish = told(api, world, "place_erase")
    assert given["approved_ids"] == {"customers": IDS} and given["settings"]["password"] == KEY
    finish({**report(part("customers", 2), seen={"customers": IDS}), "left": 0})
    round_(world)
    round_(world)
    given, finish = told(api, world, "place_look")
    assert given["kept"]["seen"] == {"customers": IDS}
    finish(report(seen={}))
    round_(world)
    row = task_of(world, req)
    assert (row.state, row.outcome) == ("done", "removed") and "kept" not in row.facts and "approved_ids" not in row.facts
    found = said(world, req)["the stripe"]
    assert found["state"] == "erased" and "looked again" in found["how_we_know"] and found["what"][0]["rows"] == 2
    assert found["notes"] == ["The vendor keeps invoices."] and found["way"] == "Erase in Stripe" and IDS[0] not in json.dumps(found, default=str)


def test_a_record_nobody_saw_needs_a_new_approval(api, world, lake):  # noqa: F811
    req = to_erase(api, world)
    _, finish = told(api, world, "place_erase")
    finish(report(part("customers", 3), seen={"customers": [*IDS, "cus_new"]}, blocked="Since the approval … Nothing was erased."))
    round_(world)
    row = task_of(world, req)
    assert row.state == "to_approve" and row.approved_by is None and "Since" in row.error and not row.facts.get("erased_at")
    path = f"/privacy/confirmations/{row.privacy_confirmation_id}/approve"
    assert api.approves("POST", path, json={"looked_at": row.facts["looked_at"]}).status_code == 200
    round_(world)
    given, _ = told(api, world, "place_erase")
    assert given["approved_ids"] == {"customers": sorted([*IDS, "cus_new"])}


def test_what_could_not_be_removed_is_stuck_and_tried_again(api, world, lake):  # noqa: F811
    req = to_erase(api, world)
    _, finish = told(api, world, "place_erase")
    finish(report(part("customers", 1), part("customers", 1, stuck="Stripe answered 403"), seen={"customers": [IDS[1]]}))
    round_(world)
    row = task_of(world, req)
    assert row.state == "stuck" and "403" in row.error and row.facts["back"] == "erase" and said(world, req)["the stripe"]["state"] == "not reachable"
    assert world.db.query(Alert).filter(Alert.alert_type == "erasure_place_stuck").count() == 1
    round_(world, hours=25)
    given, _ = told(api, world, "place_erase")
    assert given["approved_ids"] == {"customers": IDS}


def test_a_person_without_an_address_is_not_reported_as_absent(api, world, lake):  # noqa: F811
    place(api, world, "hubspot", password="canary-token")
    req = start(world)
    round_(world)
    work(world, "place_look", report(blocked="The request does not name the person by an e-mail address. Erase them there by hand and confirm it."))
    round_(world)
    row = task_of(world, req)
    assert row.state == "stuck" and row.next_at is None and row.confirmed_at is None
    answered = api.approves("POST", f"/privacy/confirmations/{row.privacy_confirmation_id}", json={"outcome": "removed", "note": "by hand"})
    assert answered.status_code == 200, answered.text


def test_a_vendor_that_takes_its_time(api, world, lake):  # noqa: F811
    req = to_erase(api, world, "atlassian", password="canary-admin-key", settings={"org_id": "o-1"})
    _, finish = told(api, world, "place_erase")
    later = part("accounts", 2, "expires", until="2099-01-01T00:00:00Z")
    finish(report(later))
    round_(world)
    round_(world)
    work(world, "place_look", report(part("accounts waiting to be deleted", 2, "expires", until="2099-01-01T00:00:00Z")))
    round_(world)
    row = task_of(world, req)
    assert row.state == "waiting" and row.next_at > privacy.now() and said(world, req)["the atlassian"]["gone_by"].startswith("2099")
    round_(world)
    assert jobs.claim(world.db, worker="w", kinds=["place_look"], lease_seconds=60) is None, "not before a day has passed"
    round_(world, hours=25)
    round_(world)
    work(world, "place_look", report(seen={}))
    round_(world)
    assert (task_of(world, req).state, task_of(world, req).outcome) == ("done", "removed")


def test_a_hold_stops_an_approved_erasure(api, world, lake):  # noqa: F811
    place(api, world, "stripe", password=KEY)
    req = start(world)
    round_(world)
    work(world, "place_look", looked(*IDS))
    round_(world)
    row = task_of(world, req)
    hold = world.add(LegalHold(bank_id=world.bank, table_ref="sales.people", reason="r", requested_by=world.user, starts_at=privacy.now()))
    world.db.commit()
    refused = api.approves("POST", f"/privacy/confirmations/{row.privacy_confirmation_id}/approve", json={"looked_at": row.facts["looked_at"]})
    assert refused.status_code == 409 and "legal hold" in refused.json()["detail"]
    assert world.db.query(PlatformJob).filter(PlatformJob.kind == "place_erase").count() == 0
    hold.released_at = privacy.now()
    world.db.commit()


def test_record_ids_stay_out_of_the_ledger(api, world, lake):  # noqa: F811
    place(api, world, "stripe", password=KEY)
    start(world)
    round_(world)
    job = jobs.claim(world.db, worker="w", kinds=["place_look"], lease_seconds=60)
    done = api.asks("POST", f"/internal/platform/jobs/{job.job_id}/finish", json={"worker": "w", "attempt": job.attempts, "ok": True, "result": looked(*IDS)})
    assert done.status_code == 200, done.text
    round_(world)
    kept = " ".join(b for (b,) in world.db.query(Evidence.body)) + json.dumps([r for (r,) in world.db.query(PlatformJob.result)])
    assert "The vendor keeps invoices." in kept and not any(i in kept for i in IDS)  # the result is there, without the ids
