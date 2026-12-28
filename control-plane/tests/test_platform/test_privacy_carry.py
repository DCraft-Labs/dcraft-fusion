"""Whoever was erased stays out when a person key, a table's name or a connection changes."""
import pytest

from app.models.connection import Stream
from app.models.platform import Evidence, SuppressedPerson, TableRule
from app.models.source_destination import Source
from app.services.platform import evidence, privacy, privacy_carry, privacy_suppress
from app.services.platform.privacy_tables import survey

PERSON = "erased.person@example.test"


def erase(db, world, *refs):
    req = world.request(PERSON)
    known = survey(db, world.bank)
    privacy_suppress.suppress(db, bank_id=world.bank, request_id=req.erasure_request_id, person_hash=req.person_hash,
                              tables=[known[r] for r in refs], created_by=world.approver)
    db.flush()
    return req


def listed(db, conn):
    return privacy_suppress.list_for(db, conn, "test")["tables"]


def stream_of(db, conn):
    return db.query(Stream).filter_by(connection_id=conn.connection_id).one()


@pytest.fixture
def lake(world):
    return world.destination("iceberg")


@pytest.fixture
def erased(db, world, lake):
    conn = world.connect(lake)
    world.person_key("mail")
    erase(db, world, "sales.people")
    return conn



@pytest.fixture
def kept():
    return {"person_field": "mail", "people": [privacy.person_hash(PERSON)]}


def test_one_person_cannot_change_the_person_key(db, world, erased, api):
    body = {"table_ref": "sales.people", "person_key": "id"}
    answer = api.asks("PUT", "/platform/table-rules", json=body)
    assert answer.status_code == 409 and "mail" in answer.json()["detail"]
    assert api.asks("PUT", "/platform/table-rules", json={**body, "person_key": None}).status_code == 409
    assert api.asks("PUT", "/platform/table-rules", json={**body, "person_key": "MAIL"}).status_code == 200  # the same column


def test_the_list_goes_by_the_column_of_the_erasure(db, world, erased, kept):
    db.query(TableRule).filter_by(table_ref="sales.people").update({"person_key": "id"})
    assert listed(db, erased) == {"sales.people": kept}
    db.query(TableRule).filter_by(table_ref="sales.people").update({"person_key": None})
    assert listed(db, erased) == {"sales.people": kept}


def test_a_new_name_of_the_target(db, world, erased, kept):
    stream_of(db, erased).destination_table_name = "People2"
    db.flush()
    assert listed(db, erased) == {"sales.people2": kept, "sales.people": kept}  # rows on their way still have the old name
    assert listed(db, erased) == {"sales.people2": kept, "sales.people": kept}
    assert db.query(SuppressedPerson).filter_by(table_ref="sales.people2").one().carried_from == "sales.people"
    noted = [r.body for r in db.query(Evidence).filter_by(chain_id=evidence.chain_of(world.bank), subject="sales.people2")]
    assert len(noted) == 1 and "kept_out_here_too" in noted[0] and PERSON not in noted[0]


def test_the_source_loaded_elsewhere(db, world, erased, kept):
    old = db.get(Source, erased.source_id)
    again = world.connect(world.destination("clickhouse", {}), schema="Copy")
    db.get(Source, again.source_id).database_name = "another"
    db.flush()
    assert listed(db, again) == {}  # another source with the same table name
    source = db.get(Source, again.source_id)
    source.host, source.port, source.database_name = "OTHER", 1, "d"
    old.host = "other"
    db.query(SuppressedPerson).update({"sources": [], "left_alone": []})  # as the upgrade leaves it
    db.flush()
    listed(db, erased)
    assert db.query(SuppressedPerson).filter_by(table_ref="sales.people").one().left_alone == ["copy.people"]
    stream_of(db, again).destination_table_name = "Later"
    db.flush()
    assert listed(db, again) == {"copy.later": kept}


def test_a_table_that_was_there_and_left_alone_is_not_touched(db, world, lake):
    first, second = world.connect(lake), world.connect(lake, schema="Other")
    second.source_id = first.source_id
    world.person_key("mail")
    db.flush()
    erase(db, world, "sales.people")
    assert set(listed(db, second)) == set()


def test_two_tables_of_one_source_with_different_keys(db, world, lake, kept):
    first, second = world.connect(lake), world.connect(lake, schema="Other")
    second.source_id = first.source_id
    world.person_key("mail")
    world.person_key("phone", ref="other.people")
    db.flush()
    erase(db, world, "sales.people", "other.people")
    assert listed(db, second)["other.people"]["person_field"] == "phone"
    stream_of(db, second).destination_table_name = "Moved"
    db.flush()
    assert listed(db, second)["other.moved"]["person_field"] == "phone"


def test_a_release_is_not_undone_by_the_next_look(db, world, erased):
    stream_of(db, erased).destination_table_name = "People2"
    db.flush()
    listed(db, erased)
    privacy_suppress.release(db, db.query(SuppressedPerson).filter_by(table_ref="sales.people2").one(), world.user)
    db.flush()
    assert "sales.people2" not in listed(db, erased)


def test_writers_stop_when_the_field_is_not_certain(db, world, erased):
    stream_of(db, erased).transform_overrides = {"transforms": [{"type": "cast", "column": "name", "output_column": "mail"}]}
    db.flush()
    entry = listed(db, erased)["sales.people"]
    assert entry["person_field"] is None and "mail" in entry["reason"]
    known = survey(db, world.bank)
    assert privacy_carry.fields(db, world.bank, known)["sales.people"].name is None


def test_customers_do_not_touch_each_other(db, world):
    """A table that nothing writes has no connection, so only the customer tells the entries apart."""
    import uuid
    from app.services.platform.privacy_tables import LakeTable
    person, other = privacy.person_hash(PERSON), uuid.uuid4()
    for bank in (world.bank, other):
        privacy_suppress.suppress(db, bank_id=bank, request_id=uuid.uuid4(), person_hash=person,
                                  tables=[LakeTable("sales.people", person_key="mail")], created_by=None)
    rows = db.query(SuppressedPerson).filter_by(table_ref="sales.people", person_hash=person).all()
    assert {r.bank_id for r in rows} == {world.bank, other}
