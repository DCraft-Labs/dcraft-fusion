"""Columns that are stored encrypted with a key per person: which can be chosen, what the writers and the erase jobs are
told, and that the key is gone at the end."""
import base64
import uuid
from datetime import timedelta

import pytest
from sqlalchemy import text

from app.models.platform import PlatformJob, TableRule
from app.services.keys import people, sealed, store
from app.services.keys.models import PersonKey
from app.services.platform import privacy, privacy_again, privacy_certificate, privacy_erasure, privacy_letters, privacy_sealed, privacy_suppress
from app.services.platform.privacy_models import EraseAgainRun

PERSON = "erased.person@example.test"


@pytest.fixture(autouse=True)
def fresh():
    store.forget()
    yield
    store.forget()


@pytest.fixture
def lake(world, api):
    """sales.people in a lake that was never loaded."""
    conn = world.connect(world.destination("iceberg"))
    world.columns(conn, "id", "mail", "name")
    world.person_key("mail")
    world.db.commit()
    return conn


def choose(api, *columns, **more):
    return api.approves("PUT", "/privacy/encrypted-tables", json={"table_ref": "sales.people", "columns": list(columns), **more})


def listed(api, conn):
    return api.asks("GET", "/internal/privacy/suppressed", params={"connection_id": str(conn.connection_id), "reader": "t"}).json()


def test_the_writers_get_the_plan(api, world, lake):
    assert "sealed" not in listed(api, lake) and listed(api, lake)["writes"] is None
    tried = choose(api, "name", try_only=True).json()
    assert tried["columns"] == ["mail", "name"] and tried["hashed"] == ["mail"] and "sealed" not in listed(api, lake)
    assert choose(api, "name").status_code == 200
    got = listed(api, lake)
    assert got["sealed"] == {"sales.people": {"person": "mail", "columns": ["mail", "name", "_cdc_misfits"], "hashed": ["mail"]}}
    assert got["writes"] == ["sales.people"]
    other = world.connect(world.destination("iceberg"), table="Orders")
    assert "sealed" not in listed(api, other)
    # The person key cannot change any more, and switching off is remembered for the old rows.
    rule = {"table_ref": "sales.people", "person_key": "name"}
    assert api.asks("PUT", "/platform/table-rules", json=rule).status_code == 409
    assert api.asks("PUT", "/platform/table-rules", json={**rule, "person_key": "mail"}).status_code == 200
    assert "sealed" in listed(api, lake), "a change of another setting keeps the option"
    assert choose(api).status_code == 200 and "sealed" not in listed(api, lake)
    table = privacy_sealed.survey(world.db, world.bank)["sales.people"]
    assert privacy_sealed.passes(world.db, world.bank, table) == [("", "mail"), ("#hash", "mail_hash")]


def test_what_cannot_be_encrypted(api, world, lake):
    db = world.db
    refuse = lambda *columns, **more: choose(api, *columns, **more).json()["detail"] if choose(api, *columns, try_only=True, **more).status_code == 409 else None
    assert "key" in refuse("id") and "no column" in refuse("nothing") and "beside" in refuse("name", hashed=["id"])
    world.columns(lake, "id", "mail", "name", "name_hash")
    assert "of its own" in refuse("name")
    db.execute(text("DELETE FROM table_schemas"))
    from app.models.platform import LakeTableStat, TableSchema
    world.add(TableSchema(connection_id=lake.connection_id, source_schema="src", source_table="People", fingerprint="f", bank_id=world.bank, primary_keys=["id"],
                          columns=[{"name": "id", "type": "long"}, {"name": "mail", "type": "string"}, {"name": "age", "type": "int"}]))
    db.commit()
    assert choose(api, "age", try_only=True).status_code == 200, "nothing was loaded yet"
    world.add(LakeTableStat(table_ref="sales.people", bank_id=world.bank, destination_id=lake.destination_id))
    db.commit()
    assert "is not text" in refuse("age") and choose(api, "mail", try_only=True).json()["notes"]
    db.query(TableRule).update({"person_key": None})
    db.commit()
    assert "person key" in refuse("mail")
    world.connect(world.destination("postgres"), table="Other")
    world.person_key("mail", "sales.other")
    db.commit()
    assert "PostgreSQL" in api.approves("PUT", "/privacy/encrypted-tables", json={"table_ref": "sales.other", "columns": ["mail"]}).json()["detail"]


CHILD = {"transforms": [{"type": "json_flatten_child", "column": "orders", "child_table": "orders", "parent_pk": "id"}]}


def test_nothing_is_saved_later_that_would_write_them_in_clear(api, world, lake):
    """The choice looks at the connections of that day. What comes afterwards must be refused, too."""
    db, streams = world.db, f"/connections/{lake.connection_id}/streams"
    assert choose(api, "name").status_code == 200
    lake.status = "draft"  # the steps of a started one need a check first (test_transform_checks.py)
    db.commit()
    ident = lake.streams[0].stream_id
    refused = api.asks("PATCH", f"{streams}/{ident}", json={"transform_steps": CHILD})
    assert refused.status_code == 409 and "second table" in refused.json()["detail"], refused.text
    db.rollback()
    # Another table whose step would make the encrypted one.
    onto = {"transforms": [{**CHILD["transforms"][0], "child_table": "People"}]}
    body = {"stream_name": "Orders", "source_table_name": "Orders", "source_schema_name": "src", "destination_table_name": "Orders", "destination_schema_name": "sales", "primary_keys": ["id"]}
    refused = api.asks("POST", streams, json={**body, "transform_steps": onto})
    assert refused.status_code == 409 and "second table" in refused.json()["detail"], refused.text
    db.rollback()
    # A PostgreSQL destination with a table of the same name.
    other = world.connect(world.destination("postgres"), table="Orders")
    other.status = "paused"
    db.commit()
    refused = api.asks("POST", f"/connections/{other.connection_id}/streams", json={**body, "source_table_name": "People", "destination_table_name": "PEOPLE"})
    assert refused.status_code == 409 and "PostgreSQL" in refused.json()["detail"], refused.text
    db.rollback()
    # Without encrypted columns nothing changes.
    assert choose(api).status_code == 200
    assert api.asks("PATCH", f"{streams}/{ident}", json={"transform_steps": CHILD}).status_code == 200


def test_it_can_be_switched_off_whatever_was_set_up_since(api, world, lake):
    assert choose(api, "name").status_code == 200
    world.connect(world.destination("postgres"))  # the same table name, past the routes
    world.db.commit()
    assert choose(api, "name").status_code == 409
    assert choose(api).status_code == 200 and "sealed" not in listed(api, lake)


def test_workers_of_the_old_format_get_no_route(api, world, lake):
    """They write by themselves and never ask what to encrypt."""
    from app.api.internal import _verify_worker_token
    from app.main import app
    app.dependency_overrides[_verify_worker_token] = lambda: "t"
    route = f"/internal/workers/w/transform-route/{lake.source_id}/src/People"
    new = {"include_settings": "false", "leaves_columns_out": "true"}
    assert api.asks("GET", route).status_code == 200
    assert choose(api, "name").status_code == 200
    refused = api.asks("GET", route)
    assert refused.status_code == 409 and "CDC_EVENT_FORMAT=2" in refused.json()["detail"]
    assert api.asks("GET", route, params=new).status_code == 200
    # What they had put into Redis before must wait there.
    waiting = lambda: api.asks("GET", f"/internal/connections/{lake.connection_id}/cdc-batch-config").json()["encrypted_tables"]
    assert waiting() == ["sales.people"]
    assert choose(api).status_code == 200 and waiting() == []


def finish(db, job, **result):
    """The worker did the job and found nobody left."""
    job.status, job.finished_at, job.result = "succeeded", privacy.now(), {"found": 0, "rows_removed": 0, **result}
    if privacy_sealed.HASH in str(job.payload):
        job.result = {**job.result, "nothing_encrypted": False}
    db.commit()


def running(db, job):
    job.status, job.attempts, job.lease_until = "running", 1, privacy.now() + timedelta(minutes=5)
    db.commit()


def work_through(api, db, req_id, on_person):
    for _ in range(8):
        for job in db.query(PlatformJob).filter(PlatformJob.status == "queued", PlatformJob.module == "privacy").all():
            running(db, job)
            answer = api.asks("GET", f"/internal/privacy/jobs/{job.job_id}/person", params={"attempt": 1})
            assert answer.status_code == 200, answer.text
            on_person(job, answer.json())
            ids = job.payload.get("erasure_request_ids") or [job.payload.get("erase_again_run_id")]
            finish(db, job, requests={i: 0 for i in ids})
        yield


def test_the_person_is_looked_for_twice_and_the_key_is_destroyed(api, world, lake, monkeypatch):
    db = world.db
    monkeypatch.setattr(privacy_letters, "sweep", lambda db, req, plan, person: plan.setdefault("letters", {}) is not None)
    monkeypatch.setattr(privacy_suppress, "ERASE_AFTER", timedelta(0))
    monkeypatch.setattr(privacy_erasure, "ERASE_AFTER", timedelta(0))
    monkeypatch.setattr(privacy_erasure, "unguarded", lambda *_: [])
    assert choose(api, "name").status_code == 200
    ask = lambda who: api.asks("POST", "/internal/keys/people", json={"connection_id": str(lake.connection_id), "people": who}).json()
    mine, other = privacy.person_hash(PERSON), privacy.person_hash("somebody.else@example.test")
    given = ask([mine, other])
    in_backup = sealed.seal(given["keys"][0]["id"], base64.b64decode(given["keys"][0]["key"]), PERSON)
    stored_hash = sealed.value_hash(base64.b64decode(given["hash_key"]), mine)

    req = world.request(PERSON)
    db.commit()
    seen = []
    for _ in work_through(api, db, req.erasure_request_id, lambda job, answer: seen.append((job.kind, answer["person_key"], answer["column_may_be_missing"],
                                                                                            sorted(p["person"] for p in answer["people"])))):
        privacy_erasure.advance(db, req)
        db.commit()
        if req.status == "completed":
            break
    assert req.status == "completed", req.plan
    assert {s[:3] for s in seen} == {(k, c, c == "mail_hash") for k in ("erase", "verify_erase") for c in ("mail", "mail_hash")}
    assert all(s[3] == [PERSON] for s in seen if s[1] == "mail") and all(stored_hash in s[3] and PERSON not in s[3] for s in seen if s[1] == "mail_hash")

    # Destroyed: the backup can no longer be read. The key of the other person stays.
    left = db.query(PersonKey).filter_by(person_hash=mine).one()
    assert left.sealed is None and left.destroyed_at and left.erasure_request_id == req.erasure_request_id
    assert people.open_keys(db, world.bank, [uuid.UUID(k["id"]) for k in given["keys"]]).keys() == {uuid.UUID(given["keys"][1]["id"])}
    assert sealed.key_id(in_backup) == left.key_id.hex and PERSON not in str(req.plan)
    assert privacy_certificate.build(db, req)["keys"]["destroyed"] == 1

    # Erased again after a restore: only the hash is left, and it is enough.
    run = world.add(EraseAgainRun(bank_id=world.bank, reason="restore", requested_by=world.user, status="approved", plan={}))
    db.commit()
    seen.clear()
    monkeypatch.setattr(privacy_again, "unguarded", lambda *_: [])
    for _ in work_through(api, db, run.erase_again_run_id, lambda job, answer: seen.append((answer["person_key"], answer["people"]))):
        privacy_again.advance(db, run)
        db.commit()
        if run.status == "completed":
            break
    assert run.status == "completed", run.plan
    assert all("person" not in p for c, found in seen if c == "mail" for p in found)
    assert any(p["person"] == stored_hash for c, found in seen if c == "mail_hash" for p in found)


def test_a_hold_keeps_the_key(db, world):
    world.connect(world.destination("iceberg"))
    rule = world.person_key("mail")
    rule.sealed = {"columns": ["mail"], "hashed": ["mail"], "ever": True}
    mine = privacy.person_hash(PERSON)
    with store.using(db):
        people.keys_for(db, world.bank, [mine])
    req = world.request(PERSON)
    kept = privacy_sealed.destroy(db, req, PERSON, ["sales.people"])
    assert kept["destroyed"] == 0 and kept["kept_because_of"] == ["sales.people"] and db.query(PersonKey).filter_by(person_hash=mine).one().sealed
    assert privacy_sealed.destroy(db, req, PERSON, [])["destroyed"] == 1


def test_every_order_of_a_uuid_is_found():
    from app.services.platform.privacy_spelling import of_bytes
    raw = bytes(range(16))
    first = of_bytes(raw)[0]
    for spelling in of_bytes(raw)[:4]:
        assert first in privacy_sealed.first_spellings(spelling), spelling
    assert "7" in privacy_sealed.first_spellings("7.0")


def test_the_file_for_duckdb(api, world, lake, monkeypatch):
    """Its two functions against the routes. DuckDB itself is not in this environment."""
    import io
    import urllib.error

    from app.services.keys import duckdb_reader
    given = api.asks("POST", "/internal/keys/people", json={"connection_id": str(lake.connection_id), "people": [privacy.person_hash(PERSON)]}).json()
    value = sealed.seal(given["keys"][0]["id"], base64.b64decode(given["keys"][0]["key"]), PERSON)
    reader = api.asks("POST", "/privacy/key-readers", json={"name": "notebook"}).json()
    calls = []

    def urlopen(request, timeout):
        calls.append(request.full_url)
        answer = api.asks("POST", request.full_url.removeprefix("https://product/api/v1"), content=request.data, headers=dict(request.headers))
        if answer.status_code >= 400:
            raise urllib.error.HTTPError(request.full_url, answer.status_code, "", {}, io.BytesIO(answer.content))
        return io.BytesIO(answer.content)

    monkeypatch.setattr(duckdb_reader.urllib.request, "urlopen", urlopen)
    run = lambda what, values: duckdb_reader._each("https://product/", reader["token"], what, values)
    with pytest.raises(duckdb_reader.NotAllowed, match="may not open"):
        run("read", [value])
    api.approves("POST", f"/privacy/key-readers/{reader['key_reader_id']}/approve")
    calls.clear()
    assert run("read", [value, None, "clear", value]) == [PERSON, None, "clear", PERSON] and len(calls) == 1
    assert run("hash", [PERSON.upper()]) == [sealed.value_hash(base64.b64decode(given["hash_key"]), privacy.person_hash(PERSON))]
    assert run("read", ["clear", None]) == ["clear", None] and len(calls) == 2, "nothing to open, nothing asked"
    assert "def add_to" in api.asks("GET", "/privacy/key-readers/duckdb").text
