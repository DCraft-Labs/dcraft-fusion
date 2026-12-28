"""Copies that nothing writes any more are still erased from, or named."""
from datetime import timedelta

import pytest

from app.models.connection import Stream
from app.models.platform import PlatformJob, SuppressedPerson
from app.services.platform import privacy_certificate, privacy_copies, privacy_erasure, privacy_known, privacy_suppress
from app.services.platform.privacy_tables import gaps, survey

PERSON = "erased.person@example.test"


@pytest.fixture
def filled(db, world):
    """A connection that has loaded sales.people into ClickHouse."""
    from app.services.platform import connect_settings
    from app.utils.crypto import encrypt_secret
    dest = world.destination("clickhouse", {"connect": {"host": "ch", "password": connect_settings.SEALED + encrypt_secret("pw")}})
    conn = world.connect(dest)
    world.columns(conn, "id", "mail")
    world.person_key("mail")
    db.flush()
    privacy_known.remember(db, world.bank)
    return dest, conn


def plan(db, world):
    req = world.request(PERSON)
    assert privacy_erasure._start(db, req)
    return req


def test_a_deleted_connection(db, world, filled):
    dest, conn = filled
    conn.is_deleted, conn.status = True, "inactive"
    db.flush()
    req = plan(db, world)
    assert [(e["table_ref"], e["engine"]) for e in req.plan["tables"].values()] == [("sales.people", "clickhouse")] and req.plan["not_covered"] == []
    assert db.query(SuppressedPerson).filter_by(erasure_request_id=req.erasure_request_id).one().table_ref == "sales.people"
    job = world.add(PlatformJob(module="privacy", kind="erase_copy", bank_id=world.bank, table_ref="sales.people", destination_id=dest.destination_id, payload={}))
    place = privacy_copies.place(db, job)
    assert (place["schema"], place["table"], place["connections"]) == ("Sales", "People", [str(conn.connection_id)])
    assert [c["name"] for c in place["columns"]] == ["id", "mail"]


@pytest.mark.parametrize("change", ["off", "gone", "renamed"])
def test_a_table_that_is_switched_off_deleted_or_renamed(db, world, filled, change):
    stream = db.query(Stream).filter_by(connection_id=filled[1].connection_id).one()
    if change == "off":
        stream.is_enabled = False
    elif change == "gone":
        db.delete(stream)
    else:
        stream.destination_table_name = "People2"
    db.flush()
    known = survey(db, world.bank)
    assert known["sales.people"].covered and known["sales.people"].destination_ids == [filled[0].destination_id]
    assert [g["table_ref"] for g in gaps(known)] == (["sales.people2"] if change == "renamed" else [])  # it has no person key yet


def test_a_deleted_destination_is_named_until_someone_says_it_is_gone(db, world, filled, api):
    dest, conn = filled
    lake = world.connect(world.destination("iceberg"))
    dest.is_deleted, dest.destination_name, conn.is_deleted = True, "old warehouse", True
    db.commit()
    ready = api.asks("GET", "/privacy/readiness").json()
    assert not ready["ready"] and [m["table_ref"] for m in ready["not_covered"]] == ["sales.people"]
    copy = ready["not_covered"][0]
    assert "old warehouse" in copy["reason"]
    req = plan(db, world)
    assert [e["engine"] for e in req.plan["tables"].values()] == ["iceberg"]  # the lake is erased all the same
    assert privacy_certificate.build(db, req)["not_covered"] == ready["not_covered"]
    path = f"/privacy/copies/{copy['known_copy_id']}/gone"
    assert api.approves("POST", path, json={}).status_code == 422
    assert api.approves("POST", path, json={"note": "The server was scrapped"}).status_code == 200
    assert api.approves("POST", path, json={"note": "The server was scrapped"}).status_code == 409
    assert api.asks("GET", "/privacy/readiness").json()["ready"]
    said = privacy_certificate.build(db, req)["said_to_be_gone"]["copies"]
    assert [(c["table_ref"], c["destination"], c["note"]) for c in said] == [("sales.people", "old warehouse", "The server was scrapped")]
    assert lake


def test_a_copy_that_is_filled_cannot_be_called_gone_and_returns_when_it_is(db, world, filled, api):
    dest, conn = filled
    row = privacy_known.of(db, world.bank, dest.destination_id, "sales.people")
    db.commit()
    assert api.approves("POST", f"/privacy/copies/{row.known_copy_id}/gone", json={"note": "dropped"}).status_code == 409
    row.gone_at = row.seen_at + timedelta(days=1)
    db.flush()
    privacy_known.remember(db, world.bank)
    assert row.gone_at is None
    assert privacy_known.remember(db, world.bank) == 0


def test_a_writer_that_asks_makes_its_copies_known(db, world):
    conn = world.connect(world.destination("iceberg"))
    other = world.connect(world.destination("iceberg"), schema="Other")
    privacy_suppress.list_for(db, conn, "test")
    assert privacy_known.of(db, world.bank, conn.destination_id, "sales.people") and not privacy_known.of(db, world.bank, other.destination_id, "other.people")


def test_two_connections_that_fill_one_table_do_not_take_turns(db, world, filled):
    dest, conn = filled
    second = world.connect(dest)
    assert privacy_known.remember(db, world.bank) == 0 and privacy_known.remember(db, connection=second) == 0
    conn.is_deleted = True
    db.flush()
    assert privacy_known.remember(db, world.bank) == 1
    assert privacy_known.of(db, world.bank, dest.destination_id, "sales.people").connection_id == second.connection_id


def test_a_draft_never_filled_anything(db, world):
    world.connect(world.destination("iceberg"), status="draft")
    assert privacy_known.remember(db, world.bank) == 0


def test_two_people_let_somebody_in_again(db, world, filled, api):
    req = plan(db, world)
    req.closed_at = req.created_at
    row = db.query(SuppressedPerson).filter_by(erasure_request_id=req.erasure_request_id).one()
    db.commit()
    path = f"/privacy/suppressed/{row.suppressed_person_id}"
    assert api.approves("POST", f"{path}/release").status_code == 409
    assert api.asks("POST", f"{path}/request-release").status_code == 200
    assert api.asks("POST", f"{path}/release").status_code == 409 and row.released_at is None
    assert api.approves("POST", f"{path}/release").json()["released_by"] == str(world.approver)
    assert privacy_suppress.list_for(db, filled[1], "test")["tables"] == {}
