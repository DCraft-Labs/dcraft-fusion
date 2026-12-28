"""Outbox tables: what can be chosen, what the worker is told, and where each event goes."""
import uuid

import pytest

from app.api.platform import capture_outbox as api
from app.models.capture_outbox import CaptureOutboxTable
from app.models.system import Alert
from app.models.platform import ColumnTag, TableRule
from app.services.platform import capture_outbox as outbox
from tests.unit.capture_db import needs_db, world  # noqa: F401

COLUMNS = ["id", "kind", "body"]


def test_names_of_event_tables():
    assert outbox.routed_name("outbox_", "order") == "outbox_order" == outbox.routed_name("outbox_", "Order")
    odd = [outbox.routed_name("e_", v) for v in ("a-b", "a.b", "../a_b", "a b" * 40)]
    assert len(set(odd)) == 4 and all(len(n) <= outbox.NAME_LIMIT and outbox.PREFIX.match(n[:40]) for n in odd)
    assert outbox.routed_name("e_", "a-b") != outbox.routed_name("e_", "a_b")


@pytest.fixture
def events(world):  # noqa: F811
    world.app.include_router(api.router, prefix="/capture")
    world.app.include_router(api.internal, prefix="/internal")
    world.app.dependency_overrides[api.worker_token] = lambda: "worker"
    source = world.source()
    columns = [{"column_name": c, "data_type": "text", "is_primary_key": c == "id"} for c in COLUMNS]
    row = world.db.get(api.Connection.source.property.mapper.class_, source)
    row.discovery_cache = {"schemas": [{"schema_name": "app", "tables": [{"table_name": t, "columns": columns} for t in ("outbox", "other")]}]}
    world.db.commit()
    connection, stream = world.connection(source, world.destination(), source_table_name="outbox", destination_table_name="outbox")
    url = f"/capture/connections/{connection}/streams/{stream}/outbox"
    return world, source, connection, stream, url


def ask(world, connection, value):
    answer = world.http.post("/internal/outbox-tables", json={"connection_id": str(connection), "source_schema": "app", "source_table": "outbox", "value": value})
    assert answer.status_code == 200, answer.text
    return answer.json()["table"], answer.json()["full"]


@needs_db
def test_switching_on_and_what_the_worker_is_told(events):
    world, source, connection, stream, url = events
    path = f"/internal/workers/w/transform-route/{source}/app/outbox"
    saved = world.http.put(url, json={"route_column": "kind", "payload_column": "body"})
    assert saved.status_code == 200 and saved.json()["table_prefix"] == "outbox_", saved.text
    assert world.http.get(path, params={"include_settings": "false"}).status_code == 409  # a worker that would copy the raw table
    told = world.http.get(path, params={"include_settings": "false", "routes_events": "true"}).json()[0]["outbox"]
    assert (told["route_column"], told["payload_column"]) == ("kind", "body")
    listed = world.http.get(f"/capture/connections/{connection}/outbox").json()
    assert listed[0]["columns"] == COLUMNS and listed[0]["settings"]["payload_column"] == "body" and not listed[0]["not_possible"]
    assert world.http.delete(url).status_code == 204
    assert world.http.get(path, params={"include_settings": "false"}).json()[0]["outbox"] is None


@needs_db
def test_what_cannot_be_an_outbox(events):
    world, _, connection, stream, url = events
    for body, word in (({"route_column": "kind", "payload_column": "kind"}, "different"), ({"route_column": "kind", "payload_column": "id"}, "key"),
                       ({"route_column": "nope", "payload_column": "body"}, "no column"),
                       ({"route_column": "kind", "payload_column": "body", "table_prefix": "A-"}, "prefix")):
        refused = world.http.put(url, json=body)
        assert refused.status_code == 422 and word in refused.json()["detail"], refused.text
    other, stream2 = world.connection(world.source("sqlserver"), world.destination(), source_table_name="outbox", destination_table_name="outbox2")
    refused = world.http.put(f"/capture/connections/{other}/streams/{stream2}/outbox", json={"route_column": "kind", "payload_column": "body"})
    assert refused.status_code == 422 and "only" in refused.json()["detail"], refused.text
    rule = TableRule(table_ref="lake.outbox", person_key="who", sealed={"columns": ["who"], "ever": True})
    world.db.add(rule)
    world.db.commit()
    assert "encrypted" in world.http.put(url, json={"route_column": "kind", "payload_column": "body"}).json()["detail"]
    world.db.delete(rule)
    world.db.add(ColumnTag(table_ref="lake.outbox", column_name="body", tag="personal"))
    world.db.commit()
    assert "protection" in world.http.put(url, json={"route_column": "kind", "payload_column": "body"}).json()["detail"]


@needs_db
def test_where_events_go(events, monkeypatch):
    world, source, connection, stream, url = events
    assert world.http.put(url, json={"route_column": "kind", "payload_column": "body", "table_prefix": "ev_"}).status_code == 200
    world.connection(source, world.db.get(api.Connection, connection).destination_id, source_table_name="other",
                     destination_table_name="ev_taken")
    assert ask(world, connection, "order") == ("ev_order", False) == ask(world, connection, "order")
    assert ask(world, connection, "") == ("outbox", False)
    assert ask(world, connection, "taken") == ("outbox", False)
    monkeypatch.setattr(outbox, "MOST_TABLES", 2)
    assert ask(world, connection, "customer") == ("ev_customer", False)
    assert ask(world, connection, "one-too-many") == ("outbox", True)
    assert {a.alert_type for a in world.db.query(Alert).all()} >= {"outbox_name_taken", "outbox_too_many_tables"}
    assert [t.table_name for t in world.db.query(CaptureOutboxTable).filter_by(stream_id=stream).order_by(CaptureOutboxTable.table_name)] == ["ev_customer", "ev_order"]
    assert {ref for _, _, _, ref in outbox.routed_tables(world.db, None)} == {"lake.ev_order", "lake.ev_customer"}
