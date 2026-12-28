"""An erasure reaches every copy of a table, in the lake and outside it."""
from datetime import timedelta

import pytest

from app.models.platform import PlatformJob, SuppressedPerson
from app.services.platform import (
    connect_settings, evidence, jobs, privacy, privacy_certificate, privacy_copies, privacy_erasure, privacy_letters,
    privacy_proof, privacy_steps, privacy_suppress)
from app.services.platform.privacy_models import SuppressionCheck
from app.services.platform.privacy_tables import survey
from app.utils.crypto import encrypt_secret

PERSON = "Secret.Person@Example.test"


@pytest.fixture(autouse=True)
def quick(monkeypatch):
    monkeypatch.setattr(privacy_erasure, "ERASE_AFTER", timedelta(0))
    monkeypatch.setattr(privacy_letters, "sweep", lambda db, req, plan, person: plan.setdefault("letters", privacy_letters.new_totals()) is not None)


def click(world):
    return world.destination("clickhouse", {"connect": {"host": "ch", "password": connect_settings.SEALED + encrypt_secret("pw")}})


def seen(db, conn):
    """The writer loads the list. The database's now() stands still here: the whole test is one transaction."""
    listed = privacy_suppress.list_for(db, conn, "test")
    db.query(SuppressionCheck).filter_by(connection_id=conn.connection_id).update({"checked_at": privacy.now()})
    return listed["tables"]


def finish(db, results):
    """Plays the worker: claims every job that is open and answers it. Returns their kinds."""
    done = []
    while job := jobs.claim(db, worker="w", kinds=list(privacy_steps.JOBS), lease_seconds=60):
        done.append((job.kind, str(job.destination_id)))
        ok, result = results(job)
        jobs.finish(db, job.job_id, worker="w", attempt=job.attempts, ok=ok, result=result if ok else None,
                    error=None if ok else result, retry=False)
        db.commit()
    return done


def test_every_copy_is_planned_erased_and_checked(db, world):
    lake, pg, ch, vec = (world.destination("iceberg"), world.destination("postgres", {"host": "p"}), click(world),
                         world.destination("qdrant", {"connect": {"url": "q"}}))
    conns = [world.connect(d) for d in (lake, pg, ch, vec)]
    world.person_key("mail")
    req = world.request(PERSON)
    privacy_erasure.advance(db, req)
    assert {e["engine"] for e in req.plan["tables"].values()} == {"iceberg", "postgres", "clickhouse", "qdrant"}
    assert db.query(SuppressedPerson).count() == 4
    assert len(req.plan["waiting_for"]) == 4 and db.query(PlatformJob).count() == 0  # no writer knows the person yet

    for c in conns:
        assert seen(db, c) == {"sales.people": {"person_field": "mail", "people": [req.person_hash]}}
    privacy_erasure.advance(db, req)

    def answer(job):
        if job.kind.startswith("verify"):
            return True, {"found": 0, "method": "read", "values_read": 5}
        evidence.append(db, bank_id=world.bank, actor="service:w", kind="erasure", subject=str(req.erasure_request_id),
                        body={"action": "rows_removed", "job_id": str(job.job_id), "rows": 2})
        return True, {"rows_removed": 2}
    first = finish(db, answer)
    assert sorted(k for k, _ in first) == ["erase", "erase_copy", "erase_copy", "erase_copy"]
    privacy_erasure.advance(db, req)
    assert sorted(k for k, _ in finish(db, answer)) == ["verify_copy", "verify_copy", "verify_copy", "verify_erase"]
    privacy_erasure.advance(db, req)
    assert req.status == "completed" and req.person_encrypted is None
    assert [e["rows"] for e in req.plan["tables"].values()] == [2, 2, 2, 2]

    from app.api.platform.privacy import _erasures_out
    shown = {(t["engine"], bool(t["destination"])) for t in _erasures_out(db, [req])[0]["tables"]}
    assert shown == {("iceberg", True), ("postgres", True), ("clickhouse", True), ("qdrant", True)}  # one row for each copy
    text = str(privacy_certificate.build(db, req)) + str(req.plan) + str(req.result)
    assert "secret.person" not in text.lower()
    assert "Time Travel" not in text and "write-ahead log" in text and "Qdrant" in text
    assert evidence.verify(db, world.bank)["ok"] is True


def test_a_person_who_is_still_found_is_erased_again_then_fails(db, world):
    conn = world.connect(click(world))
    world.person_key("mail")
    req = world.request(PERSON)
    privacy_erasure.advance(db, req)
    seen(db, conn)
    privacy_erasure.advance(db, req)
    kinds = []
    for _ in range(8):
        kinds += [k for k, _ in finish(db, lambda job: (True, {"found": 1, "rows_removed": 0}))]
        privacy_erasure.advance(db, req)
    assert kinds == ["erase_copy", "verify_copy"] * privacy_steps.MAX_ROUNDS
    assert req.status == "failed" and req.person_encrypted is not None


def test_what_cannot_be_erased_is_named(db, world):
    world.connect(world.destination("mysql"), table="Old")
    world.person_key("mail", "sales.old")
    world.connect(world.destination("snowflake", {"account": "only reads history"}), table="Cost")
    world.person_key("mail", "sales.cost")
    tables = survey(db, world.bank)
    assert all("cannot be erased" in tables[r].problem for r in ("sales.old", "sales.cost"))
    req = world.request(PERSON)
    privacy_erasure.advance(db, req)
    assert req.status == "failed"


def test_place_of_a_copy(db, world):
    dest = click(world)
    one, two = world.connect(dest, steps=[{"type": "mask", "column": "phone"}]), world.connect(dest, status="paused")
    world.columns(one, "id", "mail")
    world.columns(one, "id", "mail", "phone")
    world.connect(click(world))  # another destination: its writer has nothing to do with this one
    job = jobs.enqueue(db, module="privacy", kind="erase_copy", bank_id=world.bank, table_ref="sales.people", destination_id=dest.destination_id)
    place = privacy_copies.place(db, job)
    assert (place["kind"], place["schema"], place["table"], place["keys"]) == ("clickhouse", "Sales", "People", ["id"])
    assert place["settings"]["password"] == "pw" and len(place["steps"]) == 1
    assert [c["name"] for c in place["columns"]] == ["id", "mail", "phone"]
    assert place["connections"] == sorted([str(one.connection_id), str(two.connection_id)])
    job.bank_id = world.user  # another customer's job never gets the login
    with pytest.raises(privacy_copies.NoPlace):
        privacy_copies.place(db, job)


def test_postgres_place_has_its_password(db, world):
    dest = world.destination("postgresql", {"host": "p", "password_encrypted": encrypt_secret("pw")})
    world.connect(dest)
    job = jobs.enqueue(db, module="privacy", kind="erase_copy", bank_id=world.bank, table_ref="sales.people", destination_id=dest.destination_id)
    place = privacy_copies.place(db, job)
    assert place["kind"] == "postgres" and place["settings"] == {"host": "p", "password": "pw"} and place["columns"] == []


def test_only_a_lake_copy_is_compared_with_the_source(db, world):
    world.connect(click(world))
    with pytest.raises(privacy_proof.CannotProve):
        privacy_proof.queue(db, world.bank, "sales.people")
    lake = world.destination("iceberg")
    world.connect(lake)
    assert privacy_proof.queue(db, world.bank, "sales.people").destination_id == lake.destination_id
