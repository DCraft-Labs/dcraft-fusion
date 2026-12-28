"""What a repair may never do: touch a table under hold, bring an erased person back, send a column that is left out."""
import json
import os
import uuid
from datetime import datetime, timedelta, timezone

import pytest

from app.models.capture_choices import CaptureColumns, CaptureHold
from app.models.connection import Stream
from app.models.platform import LegalHold, ModuleSetting, SuppressedPerson, TableRule
from app.models.proofs import ProofSchedule
from app.services.platform import privacy, privacy_proof, proof_history, proof_repair, proof_rows, proof_stream

REF = "sales.people"
ADA = {"id": "7f0000000000000000000001", "mail": " Ada@Example.test", "ssn": "1"}
BOB = {"id": "7f0000000000000000000002", "mail": "bob@example.test", "ssn": "2"}


@pytest.fixture
def running(db, world):
    """A connection that sends, and what a repair puts into its stream."""
    url = os.getenv("PLATFORM_TEST_REDIS_URL")
    if not url:
        pytest.skip("PLATFORM_TEST_REDIS_URL is not set")
    import redis
    from unittest import mock
    conn = world.connect(world.destination("iceberg"))
    stream = db.query(Stream).filter(Stream.connection_id == conn.connection_id).one()
    world.columns(conn, "id", "mail", "ssn")
    db.commit()
    client = redis.from_url(url, decode_responses=True)
    key = f"fusion:sink:stream:{conn.connection_id}"
    client.xadd(key, {"task": json.dumps({"format": 2, "type": "heartbeat", "epoch": 3, "safe_pos": [50, 0, 0]})})

    class Running:
        connection, table = conn, stream
        source_rows = [ADA, BOB]

        def job(self):
            job = privacy_proof.queue(db, world.bank, REF, conn.connection_id, {"repair": True})
            db.commit()
            return job

        def send(self, job, *rows):
            with mock.patch.object(proof_rows, "read", lambda *_: [dict(r) for r in self.source_rows]):
                return proof_repair.send(db, job, list(rows), ["id"], [], 0, [40, 0, 0])

        def sent(self):
            return [json.loads(f["task"]) for _, f in client.xrange(key)][1:]

    with mock.patch.object(proof_stream._redis.__wrapped__.__globals__["settings"], "REDIS_URL", url):
        yield Running()
    client.delete(key)
    client.srem("fusion:sink:active_connections", str(conn.connection_id))
    client.close()


def again(row):
    return {"key": {"id": row["id"]}, "look": [row["id"]]}


def test_rows_go_through_the_stream_like_changes(running):
    gone = {"key": {"id": "x"}, "look": ["x"], "delete": True}
    entry, count = running.send(running.job(), again(ADA), again(BOB), gone)
    [message] = running.sent()
    assert count == 3 and entry and message["epoch"] == 3 and message["safe_pos"] == [50, 0, 0] and message["snapshot"] is False
    assert (message["dest_schema"], message["dest_table"], message["primary_keys"]) == ("Sales", "People", ["id"])
    assert [(e["op"], e["pk"]["id"], e["pos"][0]) for e in message["events"]] == [("DELETE", "x", 40), ("UPDATE", ADA["id"], 50), ("UPDATE", BOB["id"], 50)]


@pytest.mark.parametrize("table_ref, of_a_person", [(REF, False), (None, False), (REF, True), (None, True)])
def test_a_legal_hold_stops_every_repair(db, world, running, table_ref, of_a_person):
    job = running.job()
    world.add(LegalHold(bank_id=world.bank, reason="court", table_ref=table_ref, requested_by=world.user,
                        person_hash=privacy.person_hash("somebody") if of_a_person else None))
    db.commit()
    with pytest.raises(privacy_proof.CannotProve, match="legal hold"):
        running.send(job, again(BOB))
    assert running.sent() == []


def test_holds_that_do_not_apply(db, world, running):
    now = datetime.now(timezone.utc)
    world.add(LegalHold(bank_id=world.bank, reason="another table", table_ref="sales.orders", requested_by=world.user))
    world.add(LegalHold(bank_id=uuid.uuid4(), reason="another customer", requested_by=world.user))
    world.add(LegalHold(bank_id=world.bank, reason="over", requested_by=world.user, starts_at=now - timedelta(days=2), ends_at=now - timedelta(days=1)))
    db.commit()
    running.send(running.job(), again(BOB))
    assert len(running.sent()) == 1


def test_a_change_that_waits_for_a_decision_stops_it_too(db, world, running):
    job = running.job()
    world.add(CaptureHold(stream_id=running.table.stream_id, connection_id=running.connection.connection_id, fingerprint="f"))
    db.commit()
    with pytest.raises(privacy_proof.CannotProve, match="waits until somebody decides"):
        running.send(job, again(BOB))
    assert running.sent() == []


def erase(db, world, conn, person):
    world.add(TableRule(table_ref=REF, person_key="mail", bank_id=world.bank))
    world.add(SuppressedPerson(bank_id=world.bank, table_ref=REF, connection_id=conn.connection_id, person_hash=privacy.person_hash(person)))
    db.commit()


def test_somebody_erased_since_the_comparison_began_stays_away(db, world, running):
    job = running.job()
    erase(db, world, running.connection, "ada@example.test")
    running.send(job, again(ADA), again(BOB))
    [message] = running.sent()
    assert {e["pk"]["id"]: e["op"] for e in message["events"]} == {ADA["id"]: "DELETE", BOB["id"]: "UPDATE"}
    assert "ada" not in json.dumps(message).lower()


def test_an_erased_person_is_recognised_in_a_renamed_column(db, world, running):
    world.add(CaptureColumns(stream_id=running.table.stream_id, columns=["id", "email"], renames={"email": "mail"}, emptied=[{"name": "old", "type": "string"}]))
    job = running.job()
    running.source_rows = [{**{k: v for k, v in r.items() if k != "mail"}, "email": r["mail"]} for r in (ADA, BOB)]
    erase(db, world, running.connection, "ada@example.test")
    running.send(job, again(ADA), again(BOB))
    [message] = running.sent()
    by_key = {e["pk"]["id"]: e for e in message["events"]}
    assert by_key[ADA["id"]]["op"] == "DELETE" and "after" not in by_key[ADA["id"]]
    assert by_key[BOB["id"]]["after"] == {"id": BOB["id"], "mail": "bob@example.test", "old": None}  # ssn is left out


def test_numbers_are_recognised_as_erased():
    assert "42" in proof_repair._spellings(42.0) and "42" in proof_repair._spellings("42.00") and "0.5" in proof_repair._spellings("0.50")


def test_nothing_is_sent_that_was_not_asked_for(db, world, running):
    job = privacy_proof.queue(db, world.bank, REF, running.connection.connection_id)
    with pytest.raises(privacy_proof.CannotProve, match="not asked"):
        running.send(job, again(BOB))
    with pytest.raises(privacy_proof.CannotProve, match="started over"):
        job.payload = {"repair": True}
        proof_repair.send(db, job, [again(BOB)], ["id"], [], 2, [40, 0, 0])
    assert running.sent() == []


def test_a_schedule_under_hold_still_looks(db, world):
    conn = world.connect(world.destination("iceberg"))
    world.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=world.bank))
    world.add(ProofSchedule(bank_id=world.bank, connection_id=conn.connection_id, table_ref=REF, every_hours=1, options={"repair": True}))
    world.add(LegalHold(bank_id=world.bank, reason="court", requested_by=world.user))
    db.commit()
    assert proof_history.start_due(db) == 1
    from app.models.platform import PlatformJob
    from app.models.proofs import ProofRun
    job = db.query(PlatformJob).filter(PlatformJob.kind == "proof").one()
    assert not job.payload.get("repair")
    job.status, job.result = "succeeded", {"missing": 2}
    db.commit()
    proof_history.finish(db)
    run = db.query(ProofRun).one()
    assert run.verdict == "differs" and "legal hold" in run.reason
