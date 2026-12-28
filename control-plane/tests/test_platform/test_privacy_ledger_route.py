"""What a holder of the services' token may write to the ledger, and what the search keeps of an erased person."""
import uuid
from datetime import datetime, timezone

import pytest

from app.models.platform import Evidence, PlatformJob
from app.models.search import SearchQuery
from app.services.platform import evidence, privacy_searches

PERSON = "erased.person@example.test"


@pytest.fixture
def write(api, db, world):
    job = world.add(PlatformJob(module="privacy", kind="erase", bank_id=world.bank, table_ref="a.b", payload={}))
    db.commit()

    def call(kind="erasure", actor="service:lakeops", bank=None, **body):
        return api.asks("POST", PATH, json={"bank_id": str(bank or world.bank), "actor": actor, "kind": kind, "subject": "r",
                                            "body": {"job_id": str(job.job_id), "action": "rows_removed", **body}}).status_code
    return call


PATH = "/internal/platform/evidence"


def test_a_service_cannot_speak_for_a_person(write, db, world):
    assert write() == 201
    assert write(action="files_deleted") == 201 and write(action="snapshots_expired") == 201
    assert write(kind="query_decision", actor="user:the boss") == 201
    actors = [a for (a,) in db.query(Evidence.actor).filter_by(chain_id=evidence.chain_of(world.bank)).order_by(Evidence.seq)]
    assert actors == ["service:lakeops"] * 3 + ["service:user:the boss"]


def test_entries_of_people_and_of_other_customers_are_refused(write):
    for kind in ("hold", "policy_change", "ledger_copy", "job.erase", "privacy_place"):
        assert write(kind=kind) == 403
    assert write(action="approved") == 403 and write(action="released") == 403
    assert write(job_id=str(uuid.uuid4())) == 403 and write(job_id="x") == 403
    assert write(bank=uuid.uuid4()) == 403


def test_questions_that_name_the_person_are_removed(db, world):
    def asked(question, who="user:1", bank=world.bank):
        world.add(SearchQuery(event_id=uuid.uuid4(), collection_id=uuid.uuid4(), asked_at=datetime.now(timezone.utc), who=who, outcome="answered",
                              question=question, bank_id=bank))
    asked("What did Erased.Person@example.test order?")
    asked("What did others order?")
    asked(None, who=PERSON.upper())
    asked(None)
    asked(f"about {PERSON}", bank=uuid.uuid4())
    assert privacy_searches.forget(db, world.bank, PERSON) == 2
    assert db.query(SearchQuery).filter_by(bank_id=world.bank).count() == 2 and db.query(SearchQuery).count() == 3
