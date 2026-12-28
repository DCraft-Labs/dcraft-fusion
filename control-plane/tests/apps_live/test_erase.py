"""Erasing a person in an application, through everything that really runs: this control plane over HTTP and the connect
service. The application is a stand-in Salesforce, the one of these whose address a person enters."""
import csv
import io
import json
import uuid

import pytest
from sqlalchemy import text

from .conftest import until

PERSON = f"Ann.Canary.{uuid.uuid4().hex[:8]}@example.com"  # a run leaves its request behind
KEY = "canary-client-secret-of-the-erasing-app"
IDS = sorted(f"003{uuid.uuid4().hex[:12]}AAA" for _ in range(2))  # new each run: the ledger is never emptied


@pytest.fixture
def salesforce(vendor, monkeypatch):
    from app.utils import public_http

    # The stand-in has no certificate, so the https rule is lifted for this computer in this test only.
    real = public_http.parse
    monkeypatch.setattr(public_http, "parse", lambda url: url if url.startswith(vendor.url) else real(url))
    records, asked = set(IDS), []

    def query(request):
        soql = request.query["q"]
        found = ["0PA000000000001AAA"] if "PermissionsBulkApiHardDelete" in soql else sorted(records) if f"'{PERSON.lower()}'" in soql else []
        return {"done": True, "records": [{"Id": i, "IsDeleted": False} for i in found]}

    def ingest(request):
        if request.path.endswith("/batches"):
            asked.extend(row["Id"] for row in csv.DictReader(io.StringIO(request.raw.decode())))
            return 201, {}, {}
        if request.method == "GET":
            records.difference_update(asked)
            return {"state": "JobComplete", "numberRecordsFailed": 0}
        return {"id": "750000000000001AAA", "state": "Open"}

    vendor.routes.update({
        "/services/oauth2/token": lambda r: {"access_token": "t", "id": "https://login.salesforce.com/id/00D000000000001AAA/005000000000001AAA"},
        "/services/data/v68.0/queryAll": query, "/services/data/v68.0/jobs/ingest": ingest})
    return records, asked


def test_a_person_is_erased_in_salesforce(world, vendor, salesforce, server, db, monkeypatch):
    from app.auth.jwt import create_access_token
    from app.config import settings
    from app.models.auth import User
    from app.models.platform import ErasureRequest, Evidence, ModuleSetting, PlatformJob
    from app.services.platform import privacy, privacy_certificate, privacy_outside, privacy_places, privacy_requests

    records, asked = salesforce
    for gone in ("truncate privacy_confirmations, privacy_places cascade", "delete from platform_jobs where module = 'privacy'"):
        db.execute(text(gone))  # left by an earlier run of this test
    db.commit()
    hash_key = "a key for tests that is long enough"
    monkeypatch.setenv("PERSON_HASH_KEY", hash_key)
    monkeypatch.setattr(settings, "PERSON_HASH_KEY", hash_key, raising=False)
    monkeypatch.setitem(server.environment, "PERSON_HASH_KEY", hash_key)
    server.start()
    try:
        admin = db.query(User).filter(User.is_superuser.is_(True)).first()
        second = User(user_id=uuid.uuid4(), username=f"second-{uuid.uuid4().hex[:6]}", email=f"{uuid.uuid4().hex[:6]}@example.test", password_hash="x",
                      bank_id=admin.bank_id, is_superuser=True)
        db.add(second)
        if not db.query(ModuleSetting).filter(ModuleSetting.module == "privacy", ModuleSetting.bank_id == admin.bank_id).first():
            db.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=admin.bank_id))
        db.commit()
        other = {"Authorization": f"Bearer {create_access_token(user_id=second.user_id, username=second.username, is_superuser=True)}"}

        def approves(method, path, body=None):
            out = world.api.request(method, path, json=body, headers=other)
            assert out.status_code in (200, 201), out.text
            return out.json()

        made = approves("POST", "/privacy/places", {"name": "crm", "kind": "other", "how": None, "responsible_id": str(second.user_id)})
        approves("PUT", f"/privacy/places/{made['privacy_place_id']}/setup", {"way": "salesforce", "password": KEY, "settings": {
            "url": vendor.url, "client_id": "eraser"}, "items": [{"name": "Contact", "column": "Email"}]})

        def rounds():
            db.rollback()
            privacy_outside.advance_all(db)
            db.commit()

        def place():
            rounds()
            shown = world.call("GET", "/privacy/places")
            return next((p for p in shown if p["name"] == "crm" and p["state"] != "checking"), None)

        until(lambda: place(), lambda: f"the login is tried {server.log()[-1500:]}", 60)
        assert place()["state"] == "working", place()

        req = privacy_requests.create(db, bank_id=admin.bank_id, sub_tenant_id=None, person=PERSON, reason="asked to be erased", requested_by=admin.user_id,
                                      actor=admin.username)
        req.status = "approved"
        db.flush()
        privacy_places.ask(db, req)  # what an erasure does when it starts; there is no table here
        db.commit()
        request_id = req.erasure_request_id

        def task(*states):
            rounds()
            found = world.call("GET", f"/privacy/confirmations?erasure_request_id={request_id}")
            mine = next(t for t in found if t["name"] == "crm")
            assert mine["state"] != "stuck", mine["error"]
            return mine if mine["state"] in states else None

        waiting = until_value(lambda: task("to_approve"), server)
        assert [(p["name"], p["rows"], p["effect"]) for p in waiting["parts"]] == [("Contact", 2, "delete")]
        assert records == set(IDS) and not asked, "nothing goes before the approval"
        approves("POST", f"/privacy/confirmations/{waiting['privacy_confirmation_id']}/approve", {"looked_at": waiting["looked_at"]})
        done = until_value(lambda: task("done"), server)
        assert not records and sorted(asked) == IDS and done["checked"]

        db.expire_all()
        certificate = privacy_certificate.build(db, db.get(ErasureRequest, request_id))["places"]["places"]
        crm = next(p for p in certificate if p["place"] == "crm")
        assert crm["state"] == "erased" and "looked again" in crm["how_we_know"] and "backups" in crm["notes"][0]
        said = server.log() + " ".join(b for (b,) in db.query(Evidence.body)) + json.dumps(done, default=str)
        assert KEY not in said and PERSON.lower() not in said.lower() and privacy.person_hash(PERSON)
        kept = " ".join(b for (b,) in db.query(Evidence.body)) + " ".join(json.dumps(r) for (r,) in db.query(PlatformJob.result))
        assert not any(i in kept for i in IDS), "the record ids of an erased person stay neither in the ledger nor with the jobs"
    finally:
        server.stop()


def until_value(check, server):
    out = []
    until(lambda: out.append(check()) or out[-1], lambda: f"the task moves on {server.log()[-2000:]}", 90)
    return out[-1]
