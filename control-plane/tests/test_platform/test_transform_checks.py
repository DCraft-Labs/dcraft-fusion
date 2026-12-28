"""A change of a running connection is tried first, and saved only when it passed or a person said yes.

The source and the writer are stand-ins here. The writers' own previews have their own tests.
"""
from datetime import datetime, timedelta, timezone

import pytest

from app.models.connection import Stream
from app.models.contracts import TransformCheck
from app.models.platform import ColumnTag, Evidence
from app.services.platform import connect_settings, sample_rows

ROWS = [{"id": 1, "email": "ann@example.test", "n": "1.50"}, {"id": 2, "email": "bob@example.test", "n": "2.25"}]
TYPES = {"id": "long", "email": "string", "n": "decimal(10, 2)"}
HASH = {"transforms": [{"type": "mask", "column": "email", "strategy": "hash"}]}
UPPER = {"transforms": [{"type": "string_op", "column": "email", "operation": "upper"}]}
NOTHING = {"transforms": []}


def write(path, body):
    """Runs three kinds of steps, like the connect service."""
    assert path == "/v1/preview"
    types, rows = {c["name"]: TYPES.get(c["name"], "string") for c in body["columns"]}, []
    after_types = dict(types)
    for row in body["rows"]:
        after = dict(row)
        for s in body["steps"]:
            if s["type"] == "udf":
                return {"refused": "transform step 1: functions of your own do not run here"}
            if s["type"] == "cast":
                after[s["column"]], after_types[s["column"]] = int(float(after[s["column"]])), s["to_type"]
            else:
                after[s["column"]] = "#" * 8 if s["type"] == "mask" else after[s["column"]].upper()
        rows.append({"before": row, "after": after})
    return {"columns_in": [{"name": n, "type": t} for n, t in types.items()], "columns": [{"name": n, "type": t} for n, t in after_types.items()], "rows": rows}


@pytest.fixture
def people(db, world, monkeypatch):
    source = {"rows": ROWS, "reads": 0}

    def read(*_):
        source["reads"] += 1
        return sample_rows.Sample([{"name": n, "type": t} for n, t in TYPES.items()], ["id"], source["rows"])
    monkeypatch.setattr(sample_rows, "read", read)
    monkeypatch.setattr(connect_settings, "ask", write)
    conn = world.connect(world.destination("clickhouse"), table="people", steps=HASH["transforms"])
    world.add(ColumnTag(table_ref="sales.people", column_name="email", tag="personal", kind="email", set_by="person", confirmed=True, bank_id=world.bank))
    db.commit()
    stream = db.query(Stream).filter(Stream.connection_id == conn.connection_id).one()
    return conn, stream, source


def check(api, conn, stream, **asked):
    answer = api.asks("POST", "/contracts/transform-checks", json={"connection_id": str(conn.connection_id), "stream_id": str(stream.stream_id), **asked})
    assert answer.status_code == 200, answer.text
    return answer.json()


def save(api, conn, stream, **asked):
    return api.asks("PATCH", f"/connections/{conn.connection_id}/streams/{stream.stream_id}", json=asked)


def test_a_change_that_passes(api, db, people):
    conn, stream, _ = people
    stream.transform_overrides = {}
    db.query(ColumnTag).delete()
    db.commit()
    refused = save(api, conn, stream, transform_steps=UPPER)
    assert refused.status_code == 409 and "has to be checked first" in refused.json()["detail"]
    assert db.get(Stream, stream.stream_id).transform_overrides == {}
    found = check(api, conn, stream, transform_steps=UPPER)
    assert found["status"] == "passed" and found["sample_rows"] == 2 and [f["kind"] for f in found["findings"]] == ["other_values"]
    assert save(api, conn, stream, transform_steps=HASH).status_code == 409  # it counts for one change only
    assert save(api, conn, stream, transform_steps=UPPER).status_code == 200
    assert save(api, conn, stream, transform_steps=UPPER, primary_keys=["id"]).status_code == 200  # nothing changes
    check(api, conn, stream, transform_steps=NOTHING)
    assert save(api, conn, stream, transform_steps=NOTHING).status_code == 200
    assert save(api, conn, stream, transform_steps=UPPER).status_code == 409  # each check is used once


def test_a_person_decides_about_a_column_that_becomes_readable(api, db, people):
    conn, stream, _ = people
    found = check(api, conn, stream, transform_steps=NOTHING)
    assert found["status"] == "needs_person" and [f["kind"] for f in found["findings"] if f["asks"]] == ["readable"]
    held = save(api, conn, stream, transform_steps=NOTHING)
    assert held.status_code == 409 and "confirmed by a person" in held.json()["detail"]
    assert api.asks("POST", f"/contracts/transform-checks/{found['check_id']}/confirm").json()["status"] == "confirmed"
    assert save(api, conn, stream, transform_steps=NOTHING).status_code == 200
    row = db.query(TransformCheck).one()
    assert row.confirmed_by is not None and row.used_at is not None
    kept, = db.query(Evidence).filter(Evidence.kind == "transform_check")
    assert "can be read after this change" in kept.body and "example.test" not in kept.body + str(row.findings)


def test_steps_that_cannot_run(api, people):
    conn, stream, _ = people
    udf = {"transforms": [{"type": "udf", "column": "email"}]}
    answer = api.asks("POST", "/contracts/transform-checks", json={"connection_id": str(conn.connection_id), "stream_id": str(stream.stream_id),
                                                                   "transform_steps": udf})
    assert answer.status_code == 422 and "not supported for this destination" in answer.json()["detail"], "nobody is asked to confirm it"


def test_types_and_digits(api, people):
    conn, stream, _ = people
    cast = {"transforms": [*HASH["transforms"], {"type": "cast", "column": "n", "to_type": "int"}]}
    found = check(api, conn, stream, transform_steps=cast)
    assert [(f["kind"], f["column"], f["rows"]) for f in found["findings"] if f["asks"]] == [("changed_type", "n", 0), ("precision", "n", 2)]


def test_when_nothing_can_be_tried_a_person_decides(api, people, monkeypatch):
    conn, stream, source = people
    source["rows"] = []
    more = {"transforms": [*HASH["transforms"], *UPPER["transforms"]]}
    assert [f["kind"] for f in check(api, conn, stream, transform_steps=more)["findings"]] == ["not_tried"]
    # Without rows the tags still say what becomes readable
    assert [f["kind"] for f in check(api, conn, stream, transform_steps=NOTHING)["findings"]] == ["readable", "not_tried"]

    def gone(*_):
        raise connect_settings.Unavailable("The connect service does not answer.")
    monkeypatch.setattr(sample_rows, "read", gone)
    found = check(api, conn, stream, transform_steps=NOTHING)
    assert found["status"] == "needs_person" and [f["kind"] for f in found["findings"]] == ["readable", "not_tried"]


def test_what_a_check_does_not_cover(api, db, people):
    conn, stream, source = people
    more = {"transforms": [*HASH["transforms"], {"type": "string_op", "column": "id", "operation": "trim", "output_column": "id2"}]}
    # Somebody else changed the table meanwhile
    source["rows"] = []
    found = check(api, conn, stream, transform_steps=more)
    api.asks("POST", f"/contracts/transform-checks/{found['check_id']}/confirm")
    stream.primary_keys = ["id", "n"]
    db.commit()
    assert save(api, conn, stream, transform_steps=more).status_code == 409
    stream.primary_keys = ["id"]
    # A tag that is new since then
    tag = ColumnTag(table_ref="sales.people", column_name="n", tag="financial", kind="amount", set_by="person", confirmed=True, bank_id=conn.bank_id)
    db.add(tag)
    db.commit()
    assert save(api, conn, stream, transform_steps=more).status_code == 409
    db.delete(tag)
    # A check of the day before yesterday
    row = db.query(TransformCheck).one()
    row.created_at = datetime.now(timezone.utc) - timedelta(days=2)
    db.commit()
    assert save(api, conn, stream, transform_steps=more).status_code == 409


def test_drafts_and_other_settings_need_none(api, db, people):
    conn, stream, source = people
    assert save(api, conn, stream, destination_table_name="people").status_code == 200
    assert check(api, conn, stream, transform_steps=HASH)["status"] == "not_needed"
    conn.status = "draft"
    db.commit()
    assert save(api, conn, stream, transform_steps=UPPER).status_code == 200 and source["reads"] == 0
    # A connection that ran and was set back to a draft has rows at the destination
    conn.initial_load_started_at = datetime.now(timezone.utc)
    db.commit()
    assert save(api, conn, stream, transform_steps=NOTHING).status_code == 409


def test_a_table_that_is_added(api, db, people):
    conn, stream, _ = people
    table = {"source_schema_name": "src", "source_table_name": "people2", "destination_schema_name": "sales", "destination_table_name": "people2", "primary_keys": ["id"]}
    route = f"/connections/{conn.connection_id}/streams"
    assert api.asks("POST", route, json={"stream_name": "p", **table}).status_code == 201  # a plain copy
    table.update(source_table_name="people3", destination_table_name="people3", primary_keys=["n"], transform_steps=UPPER)
    assert api.asks("POST", route, json={"stream_name": "p", **table}).status_code == 409
    found = api.asks("POST", "/contracts/transform-checks", json={"connection_id": str(conn.connection_id), **table}).json()
    assert found["status"] == "needs_person" and [f["text"] for f in found["findings"] if f["asks"]] == [
        "The source does not promise that n is different in every row. Rows with the same key replace each other."]
    api.asks("POST", f"/contracts/transform-checks/{found['check_id']}/confirm")
    assert api.asks("POST", route, json={"stream_name": "p", **table}).status_code == 201
    # A masked table that is taken out and added again without its mask
    assert api.asks("DELETE", f"{route}/{stream.stream_id}").status_code == 204
    again = {"stream_name": "p", "source_schema_name": "src", "source_table_name": "people", "destination_schema_name": "sales", "destination_table_name": "people", "primary_keys": ["id"]}
    assert api.asks("POST", route, json=again).status_code == 409


def test_another_customer(api, db, people, world):
    conn, stream, _ = people
    found = check(api, conn, stream, transform_steps=NOTHING)
    from app.auth.dependencies import CurrentUser, get_current_user
    from app.main import app
    import uuid
    app.dependency_overrides[get_current_user] = lambda: CurrentUser(user_id=uuid.uuid4(), username="o", email="o@example.test", bank_id=uuid.uuid4(), sub_tenant_id=uuid.uuid4(),
                                                                     is_superuser=False, roles=[], permissions=["connections:update"])
    assert api.asks("POST", f"/contracts/transform-checks/{found['check_id']}/confirm").status_code in (403, 404)
    assert db.query(TransformCheck).one().status == "needs_person"
