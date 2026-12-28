"""Rows that say nothing about who may read them."""
import hashlib
import hmac
import json

import httpx

from .conftest import PORTS, until


def test_rows_without_rights_are_stored_and_seen_by_nobody(world, vendor, connect):
    tickets = [{"id": 1, "title": "open", "who": ["user:ann@x.com"]}, {"id": 2, "title": "no word about rights"}]
    vendor.routes["/tickets"] = lambda r: {"data": tickets}
    source = world.source("rest", url=vendor.url, auth="none", poll_seconds=30,
                          tables=json.dumps([{"name": "tickets", "path": "/tickets", "items": "data", "key": "id", "complete": True}]))
    plain = world.store(vendor, "title")
    schema = world.api.post(f"/sources/{source}/discover").json()
    name = schema["schemas"][0]["schema_name"] if "schemas" in schema else "rest"
    world.connection(source, plain, name, {"tickets": ["id"]})
    until(lambda: len(world.rows("select 1 from search.tickets")) == 2, lambda: f"the copy ({world.alerts()} {connect.log()[-2000:]})")
    assert world.rows("select count(*) from search.tickets where _cdc_readers <> '{}' or _cdc_limited_to <> '{}'")[0][0] == 0
    # One click at the destination does not open them.
    out = world.api.patch(f"/connect/destinations/{plain}", json={"settings": {"rights": "everyone"}})
    assert out.status_code == 409, out.text


def test_a_reader_who_is_taken_out_of_a_row(world, vendor, connect, record_property):
    row = {"id": 1, "title": "plan", "who": ["user:ann@x.com", "user:bob@x.com"]}
    vendor.routes["/tickets"] = lambda r: {"data": [row, {"id": 2, "title": "says nothing"}]}
    source = world.source("rest", url=vendor.url, auth="none", poll_seconds=10,
                          tables=json.dumps([{"name": "tickets", "path": "/tickets", "items": "data", "key": "id", "complete": True}]))
    store = world.store(vendor, "title", rights="column", rights_column="who")
    world.connection(source, store, "rest", {"tickets": ["id"]})
    until(lambda: world.readers("tickets", "id", "1") and world.readers("tickets", "id", "2"), lambda: f"the copy ({world.alerts()} {connect.log()[-1500:]})")
    assert sorted(world.readers("tickets", "id", "1")[0]) == ["user:ann@x.com", "user:bob@x.com"]
    assert world.readers("tickets", "id", "2")[0] == []
    row["who"] = ["user:bob@x.com"]
    took = until(lambda: world.readers("tickets", "id", "1")[0] == ["user:bob@x.com"], "the end of the right", 60)
    record_property("reader taken out, seconds", round(took, 1))


def deliver(world, source, secret=b"made-up-secret-0123"):
    body = b'{"title":"hello"}'
    signed = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    path = world.call("GET", f"/connect/sources/{source}/address")["path"]
    return httpx.post(f"http://127.0.0.1:{PORTS['hooks']}{path}", content=body, timeout=20, headers={
        "X-Hub-Signature-256": signed, "X-GitHub-Delivery": "d1", "X-GitHub-Event": "issues", "Content-Type": "application/json"}).status_code


def test_events_of_a_webhook_are_seen_by_nobody(world, vendor, connect):
    source = world.source("webhook", endpoint="tests", scheme="github", secret="made-up-secret-0123")
    world.connection(source, world.store(vendor, "body"), "webhook", {"events": ["event_id"]})
    until(lambda: deliver(world, source) == 200, lambda: f"the acceptance of an event ({world.alerts()} {connect.log()[-1500:]})")
    assert deliver(world, source, b"another-secret-01234") == 401
    until(lambda: world.rows("select 1 from search.events"), lambda: f"the copy ({world.alerts()} {connect.log()[-1500:]})")
    assert world.rows("select count(*) from search.events where _cdc_readers <> '{}'")[0][0] == 0


def test_a_key_that_events_do_not_have_is_reported_at_once(world, vendor, connect):
    """No event could be stored. Nobody has to wait for one to hear that, and senders are asked to keep them."""
    source = world.source("webhook", endpoint="tests", scheme="github", secret="made-up-secret-0123")
    world.connection(source, world.store(vendor, "body"), "webhook", {"events": ["no_such_column"]})
    until(lambda: any("no_such_column" in a for a in world.alerts()), lambda: f"an alert ({world.alerts()} {connect.log()[-1500:]})")
    assert deliver(world, source) == 503
