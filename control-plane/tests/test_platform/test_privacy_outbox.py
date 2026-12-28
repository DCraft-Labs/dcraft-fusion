"""Event tables of an outbox: an erasure knows them, reaches them and never compares them with a source."""
import uuid

import pytest

from app.models.connection import Stream
from app.models.platform import SuppressedPerson, TableRule
from app.services.platform import privacy_copies, privacy_erasure, privacy_known, privacy_proof, privacy_tables
from app.services.platform.privacy_models import KnownCopy

models = pytest.importorskip("app.models.capture_outbox")
PERSON = "erased.person@example.test"


@pytest.fixture
def outbox(world):
    """sales.outbox is read as events; those of the kind "order" have been sent to sales.outbox_order."""
    conn = world.connect(world.destination("postgres", {"host": "h", "database": "d", "username": "u", "password": "p"}), table="outbox")
    stream = conn.streams[0]
    world.add(models.CaptureOutbox(stream_id=stream.stream_id, connection_id=conn.connection_id, route_column="kind", payload_column="body", table_prefix="outbox_"))
    world.add(models.CaptureOutboxTable(stream_id=stream.stream_id, connection_id=conn.connection_id, table_name="outbox_order", route_value="order"))
    world.columns(conn, "id", "kind", "mail", table="outbox:outbox_order")
    world.db.commit()
    return conn


def survey(world):
    return privacy_tables.survey(world.db, world.bank)


def test_an_event_table_is_not_forgotten(api, world, outbox):
    """Nobody chose this table, so without a person key it must be shown as not reached."""
    missed = {g["table_ref"]: g["reason"] for g in api.asks("GET", "/privacy/readiness").json()["not_covered"]}
    assert "person key" in missed["sales.outbox_order"]
    world.person_key("mail", "sales.outbox_order")
    world.db.commit()
    answer = api.asks("GET", "/privacy/readiness").json()
    assert "sales.outbox_order" not in {g["table_ref"] for g in answer["not_covered"]} and answer["stored_in"]["sales.outbox_order"] == ["postgres"]


def test_an_erasure_reaches_it(api, world, outbox):
    db = world.db
    world.person_key("mail", "sales.outbox_order")
    req = world.request(PERSON)
    privacy_erasure._start(db, req)
    db.commit()
    assert [e["table_ref"] for e in req.plan["tables"].values()] == ["sales.outbox_order"]
    assert [r.table_ref for r in db.query(SuppressedPerson)] == ["sales.outbox_order"]
    told = api.asks("GET", "/internal/privacy/suppressed", params={"connection_id": str(outbox.connection_id), "reader": "t"}).json()
    assert told["writes"] == ["sales.outbox", "sales.outbox_order"] and told["tables"]["sales.outbox_order"]["person_field"] == "mail"
    # What the worker is told that erases.
    from types import SimpleNamespace
    job = SimpleNamespace(destination_id=outbox.destination_id, bank_id=world.bank, table_ref="sales.outbox_order")
    place = privacy_copies.place(db, job)
    assert (place["schema"], place["table"], place["keys"], place["steps"]) == ("Sales", "outbox_order", ["id"], [])
    assert [c["name"] for c in place["columns"]] == ["id", "kind", "mail"], "its own columns, not those of the outbox"


@pytest.mark.parametrize("end", ["switched off", "stream deleted"])
def test_it_stays_known(world, outbox, end):
    db = world.db
    world.person_key("mail", "sales.outbox_order")
    privacy_known.remember(db, world.bank)
    copy = db.query(KnownCopy).filter_by(table_ref="sales.outbox_order").one()
    with pytest.raises(privacy_known.StillFilled):
        privacy_known.say_gone(db, copy, uuid.uuid4(), None)
    if end == "switched off":
        db.query(models.CaptureOutbox).delete()
    else:
        db.query(Stream).filter(Stream.connection_id == outbox.connection_id).delete()
    db.commit()
    db.expire_all()
    privacy_known.remember(db, world.bank)
    table = survey(world)["sales.outbox_order"]
    assert table.covered and not table.feeds and table.old[0].reason is None and table.destination_ids == [outbox.destination_id]
    privacy_known.say_gone(db, copy, uuid.uuid4(), None)


def test_it_is_never_compared_with_a_source(world, outbox):
    """The outbox at the source holds other rows. A repair would bring events back or remove them."""
    for ref in ("sales.outbox", "sales.outbox_order"):
        with pytest.raises(privacy_proof.CannotProve, match="outbox"):
            privacy_proof.check(world.db, world.bank, ref, outbox.connection_id)
    world.db.query(models.CaptureOutbox).delete()
    assert not survey(world)["sales.outbox"].feeds[0].outbox


def test_encrypted_columns_do_not_leave_through_an_outbox(api, world):
    from app.api.internal import _verify_worker_token
    from app.main import app
    app.dependency_overrides[_verify_worker_token] = lambda: "t"
    db, conn = world.db, world.connect(world.destination("iceberg"), table="outbox")
    stream = conn.streams[0]
    world.columns(conn, "id", "mail", "name", "body", table="outbox")
    world.columns(conn, "id", "mail", "name", table="outbox:outbox_order")
    world.person_key("mail", "sales.outbox")
    world.person_key("mail", "sales.outbox_order")
    db.commit()
    choose = lambda ref, *columns: api.approves("PUT", "/privacy/encrypted-tables", json={"table_ref": ref, "columns": list(columns)})
    route = lambda: api.asks("GET", f"/internal/workers/w/transform-route/{conn.source_id}/src/outbox",
                             params={"include_settings": "false", "leaves_columns_out": "true", "routes_events": "true"})
    assert choose("sales.outbox", "name").status_code == 200 and route().status_code == 200
    world.add(models.CaptureOutbox(stream_id=stream.stream_id, connection_id=conn.connection_id, route_column="name", payload_column="body", table_prefix="outbox_"))
    world.add(models.CaptureOutboxTable(stream_id=stream.stream_id, connection_id=conn.connection_id, table_name="outbox_order", route_value="order"))
    db.commit()
    assert route().status_code == 409 and "outbox" in route().json()["detail"], "switched on after the choice"
    assert choose("sales.outbox", "name").status_code == 409
    assert choose("sales.outbox").status_code == 200 and route().status_code == 200
    # The event table itself can store them encrypted.
    assert choose("sales.outbox_order", "name").status_code == 200, choose("sales.outbox_order", "name").text
    told = api.asks("GET", "/internal/privacy/suppressed", params={"connection_id": str(conn.connection_id), "reader": "t"}).json()
    assert told["sealed"]["sales.outbox_order"]["columns"][:2] == ["mail", "name"]
    assert db.query(TableRule).filter_by(table_ref="sales.outbox").one().sealed["columns"] == []
