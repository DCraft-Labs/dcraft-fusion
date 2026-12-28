"""An erased person leaves the list of people that Okta and Entra sent, and does not come back."""
import uuid

import pytest

from app.models.directory import Directory, DirectoryPerson
from app.models.platform import SuppressedPerson
from app.models.source_destination import Source
from app.services.platform import directories, privacy, privacy_certificate, privacy_erasure

ADA, BOB = {"id": "00u1", "email": "ada@x.io", "groups": ["hr"]}, {"id": "00u2", "email": "bob@x.io", "groups": ["hr"]}


@pytest.fixture
def okta(world):
    def make(bank):
        source = world.add(Source(source_name=f"o-{uuid.uuid4().hex[:6]}", connector_definition_id=world.kind("okta", "source"), connector_version="1",
                                  host="h", port=1, database_name="d", username="u", password_encrypted="x", bank_id=bank))
        world.add(Directory(source_id=source.source_id, bank_id=bank))
        assert directories.hold(world.db, source.source_id, "run")
        assert directories.store(world.db, source.source_id, "run", [], [ADA, BOB], privacy.now())
        return source.source_id
    return make


def emails(db, source_id):
    db.expire_all()
    return sorted(e for (e,) in db.query(DirectoryPerson.email).filter(DirectoryPerson.source_id == source_id))


def test_an_erased_person_leaves_the_directory_and_stays_out(db, world, okta):
    mine, foreign = okta(world.bank), okta(uuid.uuid4())
    before = db.get(Directory, mine).version
    dest = world.destination("postgresql")
    world.columns(world.connect(dest), "id", "email")
    world.person_key("email")
    req = world.request(" ADA@X.io ")
    privacy_erasure.advance(db, req)
    assert req.status == "running", req.result
    assert emails(db, mine) == ["bob@x.io"] and emails(db, foreign) == ["ada@x.io", "bob@x.io"]
    assert db.get(Directory, mine).version > before  # the policy service must notice it
    assert privacy_certificate.build(db, req)["directories"]["people_removed"] == 1
    # The next readings name her again, also with a new address.
    assert directories.store(db, mine, "run", [], [ADA, BOB], privacy.now())
    assert emails(db, mine) == ["bob@x.io"]
    # A row that a restored backup brought back goes with the next reading.
    world.add(DirectoryPerson(source_id=mine, person_id=ADA["id"], email=ADA["email"], groups=[], mark=privacy.now()))
    assert directories.store(db, mine, "run", [], [ADA], privacy.now())
    assert emails(db, mine) == ["bob@x.io"]
    # Once the entry is released, she may come back.
    db.query(SuppressedPerson).update({"released_at": privacy.now()})
    assert directories.store(db, mine, "run", [], [ADA], privacy.now())
    assert emails(db, mine) == ["ada@x.io", "bob@x.io"]


def test_a_person_erased_by_the_id_of_the_directory(db, world, okta):
    mine = okta(world.bank)
    world.columns(world.connect(world.destination("postgresql")), "id", "okta_id")
    world.person_key("okta_id")
    privacy_erasure.advance(db, world.request("00u2"))
    assert emails(db, mine) == ["ada@x.io"]
