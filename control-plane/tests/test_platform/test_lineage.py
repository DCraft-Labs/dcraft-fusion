"""Lineage of real rows of the settings: graph, search both ways, versions, exports, tags and owners."""
import csv
import io
import json
import uuid
from datetime import datetime, timedelta, timezone

import pytest

from app.models.lineage import LineageVersion
from app.models.platform import ColumnTag, Finding
from app.services.platform import lineage_schedule, lineage_versions

LOWER = {"type": "string_op", "column": "email", "op": "lower", "output_column": "mail"}
HASH = {"type": "mask", "column": "phone", "strategy": "hash"}


def tag(world, ref, column, tag="personal"):
    return world.add(ColumnTag(table_ref=ref, column_name=column, tag=tag, set_by="person", confirmed=True, bank_id=world.bank))


def postgres(world, database="shop"):
    return world.destination("postgresql", {"host": "db.example", "port": 5432, "database_name": database, "username": "u", "password": "secret-pw"})


@pytest.fixture
def shop(world):
    conn = world.connect(postgres(world), steps=[LOWER, HASH, {"type": "expression", "expression": "(SELECT 1)", "output_column": "odd"}])
    world.columns(conn, "id", "email", "phone")
    return conn


def table(api, **params):
    line, = api.asks("GET", "/lineage/tables", params=params).json()["tables"]
    return line


def test_the_columns_of_a_table(api, shop, world):
    tag(world, "sales.people", "email")
    line = table(api)
    assert (line["table_ref"], line["columns"], line["not_sure"], line["known"], line["owner"]) == ("sales.people", 5, 1, "sent", None)
    body = api.asks("GET", f"/lineage/tables/{line['stream_id']}").json()
    columns = {c["name"]: c for c in body["targets"][0]["columns"]}
    assert columns["mail"]["from"] == [{"column": "email", "how": "changed"}] and columns["mail"]["steps"] == [1]
    assert columns["phone"]["from"] == [{"column": "phone", "how": "hashed"}]
    assert not columns["odd"]["sure"] and "query" in columns["odd"]["why"]
    assert columns["email"]["tags"] == ["personal"]
    assert body["targets"][0]["namespace"] == "postgres://db.example:5432" and body["targets"][0]["dataset"] == "shop.Sales.People"
    assert "secret-pw" not in json.dumps(body)


def test_another_customer_sees_nothing(api, db, shop):
    from app.models.connection import Connection
    db.query(Connection).filter(Connection.connection_id == shop.connection_id).update({"bank_id": uuid.uuid4()})
    db.commit()
    assert api.asks("GET", "/lineage/tables").json()["tables"] == []
    assert api.asks("GET", "/lineage/search", params={"q": "email"}).json() == []


def test_search_both_ways_through_two_connections(api, db, shop, world):
    """The first connection fills a PostgreSQL table, the second one reads it."""
    from app.models.connection import Connection, Stream
    from app.models.source_destination import Source
    second = world.connect(world.destination("iceberg", {"catalog_uri": "http://user:pw@nessie:19120/iceberg", "namespace": "lake"}), schema="lake")
    source = db.get(Source, second.source_id)
    source.connector_definition_id = world.kind("postgresql", "source")
    source.host, source.port, source.database_name = "DB.example", 5432, "shop"
    stream = db.query(Stream).filter(Stream.connection_id == second.connection_id).one()
    stream.source_schema_name = "Sales"
    db.flush()
    world.columns(second, "id", "mail").source_schema = "Sales"
    db.commit()
    db.expire_all()
    found = api.asks("GET", "/lineage/search", params={"q": "mail"}).json()
    assert found[0]["column"] == "mail"
    end = next(f for f in found if f["table"] == "lake.people")
    assert end["namespace"] == "iceberg:http://nessie:19120/iceberg"
    where = {k: end[k] for k in ("namespace", "dataset", "column")}
    up = api.asks("GET", "/lineage/trace", params=where).json()["upstream"]["edges"]
    assert [(e["depth"], e["from"]["column"], e["to"]["column"], e["how"]) for e in up] == [(1, "mail", "mail", "same"), (2, "email", "mail", "changed")]
    start = up[-1]["from"]
    down = api.asks("GET", "/lineage/trace", params={k: start[k] for k in where}).json()["downstream"]["edges"]
    assert {(e["to"]["table"], e["to"]["column"]) for e in down} == {("sales.people", "email"), ("sales.people", "mail"), ("lake.people", "mail")}
    assert db.query(Connection).count() == 2
    # The tag is on the first table only: both columns made from it are missing one.
    tag(world, "sales.people", "email")
    rows = {(u["table_ref"], u["column"]): u for u in api.asks("GET", "/lineage/untagged").json()}
    assert rows.keys() == {("sales.people", "mail"), ("lake.people", "mail")}
    assert rows["lake.people", "mail"]["comes_from"] == "sales.people.email"


def test_a_missing_tag_becomes_a_finding_and_goes_away(db, shop, world):
    tag(world, "sales.people", "email")
    tag(world, "sales.people", "phone")
    lineage_schedule.untagged_findings(db, world.bank)
    found = db.query(Finding).filter(Finding.kind == "untagged_copy").one()
    assert found.status == "open" and [c["column"] for c in found.detail["columns"]["items"]] == ["mail"]
    tag(world, "sales.people", "mail", "none")  # a person looked at it
    lineage_schedule.untagged_findings(db, world.bank)
    db.refresh(found)
    assert found.status == "resolved"


def test_what_it_was_on_an_earlier_day(api, db, shop, world):
    from app.models.connection import Stream
    assert lineage_versions.refresh(db) == {"new": 1, "ended": 0}
    assert lineage_versions.refresh(db) == {"new": 0, "ended": 0}
    first = db.query(LineageVersion).one()
    first.valid_from = datetime.now(timezone.utc) - timedelta(days=30)
    stream = db.query(Stream).filter(Stream.connection_id == shop.connection_id).one()
    stream.transform_overrides = {"transforms": [HASH]}
    shop.connection_name = "another name"
    db.commit()
    assert lineage_versions.refresh(db)["new"] == 1
    then = (datetime.now(timezone.utc) - timedelta(days=9)).isoformat()
    assert table(api, at=then)["columns"] == 5 and table(api)["columns"] == 3
    found = api.asks("GET", "/lineage/search", params={"q": "mail", "at": then}).json()
    assert "mail" in {f["column"] for f in found}
    versions = api.asks("GET", f"/lineage/tables/{stream.stream_id}/versions").json()
    assert [v["changes"] for v in versions] == [["Columns gone: mail, odd"], ["First version that was recorded"]]
    early = api.asks("GET", "/lineage/tables", params={"at": "2020-01-01T00:00:00Z"})
    assert early.status_code == 404 and "The record starts at" in early.json()["detail"]
    shop.is_deleted = True
    db.commit()
    assert lineage_versions.refresh(db) == {"new": 0, "ended": 1}
    assert table(api, at=then)["columns"] == 5 and api.asks("GET", "/lineage/tables").json()["tables"] == []


def test_only_a_new_name_is_no_new_version(db, shop):
    lineage_versions.refresh(db)
    shop.connection_name = "other"
    db.commit()
    assert lineage_versions.refresh(db) == {"new": 0, "ended": 0}


def test_document_text_in_a_vector_store(api, db, world):
    from app.services.platform.connect_settings import KEY
    dest = world.destination("qdrant", {KEY: {"url": "https://q.example:6333", "text_columns": "files: title, body", "keep_columns": "files: owner",
                                              "rights": "access", "replace_personal": "email"}})
    conn = world.connect(dest, table="files", schema="drive", steps=[{"type": "mask", "column": "owner", "strategy": "last4"}])
    world.columns(conn, "id", "title", "body", "owner", "size", table="files")
    body = api.asks("GET", f"/lineage/tables/{table(api)['stream_id']}").json()
    columns = {c["name"]: [(o["column"], o["how"]) for o in c["from"]] for c in body["targets"][0]["columns"]}
    assert columns == {"_cdc_text": [("title", "changed"), ("body", "changed")], "_cdc_embedding": [("title", "changed"), ("body", "changed")],
                       "owner": [("owner", "partial")]}
    assert "email" in body["notes"][0]


def test_exports(api, db, shop, world):
    tag(world, "sales.people", "email")
    api.asks("PUT", "/lineage/owners", json={"table_ref": "sales.people", "user_id": str(person(db, world))})
    event = json.loads(api.asks("GET", "/lineage/export", params={"format": "openlineage"}).text)
    assert event["schemaURL"].endswith("#/$defs/JobEvent") and "run" not in event and {"eventTime", "producer", "job"} <= event.keys()
    facets = event["outputs"][0]["facets"]
    field = facets["columnLineage"]["fields"]["phone"]["inputFields"][0]
    assert field["field"] == "phone" and field["transformations"][0]["masking"] is True
    assert (field["namespace"], field["name"]) == (event["inputs"][0]["namespace"], event["inputs"][0]["name"])
    assert facets["ownership"]["owners"] == [{"name": "Kim Lee", "type": "MAINTAINER"}]
    rows = list(csv.DictReader(io.StringIO(api.asks("GET", "/lineage/export", params={"format": "csv"}).text)))
    mail = next(r for r in rows if r["column"] == "mail")
    assert (mail["source_column"], mail["what_happens"], mail["responsible"]) == ("email", "changed by a transform step", "Kim Lee")
    assert next(r for r in rows if r["column"] == "odd")["sure"] == "no"


def person(db, world, bank=None, active=True):
    from app.models.auth import User
    name = uuid.uuid4().hex
    row = User(username=name, email=f"{name}@example.test", password_hash="x", full_name="Kim Lee", bank_id=bank or world.bank, is_active=active)
    return world.add(row).user_id


def test_owners(api, db, shop, world):
    def put(user):
        return api.asks("PUT", "/lineage/owners", json={"table_ref": "Sales.People", "user_id": str(user) if user else None})
    assert put(person(db, world, bank=uuid.uuid4())).status_code == 422
    assert put(person(db, world, active=False)).status_code == 422
    kim = person(db, world)
    assert put(kim).json() == {"user_id": str(kim), "name": "Kim Lee", "active": True}
    assert put(person(db, world)).status_code == 200  # another person takes over
    assert table(api)["owner"]["name"] == "Kim Lee" and len(api.asks("GET", "/lineage/owners").json()) == 1
    assert put(None).json() is None and table(api)["owner"] is None
