"""Data contracts: versions, what the writers get and report, alerts, decisions, export, the gate of the capture side."""
import uuid
from datetime import datetime, timedelta, timezone

import pytest
import yaml
from sqlalchemy import text

from app.models.connection import Stream
from app.models.contracts import ContractReader, DataContractCount
from app.models.system import Alert
from app.services.platform import contracts_watch
from app.services.platform.contracts_body import Body, number_text, schema_breaks
from app.services.platform.contracts_gate import breaks

COLUMNS = [{"name": "id", "type": "long", "nullable": False}, {"name": "status", "type": "string", "nullable": True},
           {"name": "amount", "type": "decimal", "nullable": True}]


@pytest.fixture
def orders(db, world):
    conn = world.connect(world.destination("clickhouse"), table="orders", schema="Shop")
    schema(world, conn, COLUMNS)
    db.commit()
    return conn, db.query(Stream).filter(Stream.connection_id == conn.connection_id).one()


def schema(world, conn, columns, keys=("id",)):
    row = world.columns(conn, table="orders")
    row.columns, row.primary_keys = columns, list(keys)
    world.db.commit()
    return row


def save(api, stream, number=0, **change):
    body = api.asks("GET", f"/contracts/for-table/{stream.stream_id}").json()["body"]
    for c in body["columns"]:
        c.update(change.get(c["name"], {}))
    body.update(change.get("body", {}))
    return api.asks("PUT", f"/contracts/for-table/{stream.stream_id}", json={"body": body, "expected_number": number})


def report(api, conn, **more):
    digest = api.asks("GET", f"/internal/contracts/{conn.connection_id}").json()["digest"]
    answer = api.asks("POST", f"/internal/contracts/{conn.connection_id}/report", json={"digest": digest, **more})
    assert answer.status_code == 204, answer.text


@pytest.fixture
def worker(api):
    """The routes in app/api/internal.py have a token check of their own."""
    from app.api.internal import _verify_worker_token
    from app.main import app
    app.dependency_overrides[_verify_worker_token] = lambda: "x"
    return api


def alerts(db, kind=None):
    rows = db.query(Alert).filter(Alert.resolved.is_(False))
    return (rows.filter(Alert.alert_type == kind) if kind else rows).all()


@pytest.mark.parametrize("text,same", [("7", "7"), ("7.0", "7"), ("7.10", "7.1"), ("7e0", "7"), ("1E2", "100"), ("-0.50", "-0.5"), ("0.0", "0"), ("100", "100")])
def test_numbers_have_one_text(text, same):
    assert number_text(text) == same


@pytest.mark.parametrize("columns", [
    [{"name": "a", "allowed": []}], [{"name": "a", "type": "int", "allowed": ["x"]}], [{"name": "a"}, {"name": "A"}], [{"name": "a", "type": "list", "allowed": ["1"]}]])
def test_a_contract_that_means_nothing_is_refused(columns):
    with pytest.raises(ValueError):
        Body(columns=columns)


def test_first_proposal_versions_and_two_people(api, orders):
    conn, stream = orders
    first = save(api, stream).json()
    assert (first["number"], first["table_ref"], first["writer"], first["owner"]) == (1, "shop.orders", "not_yet", None)
    assert [c["required"] for c in first["body"]["columns"]] == [True, False, False] and first["body"]["keys"] == ["id"]
    assert save(api, stream, 1).json()["number"] == 1  # nothing changed
    assert save(api, stream, 1, amount={"allowed": ["1.50", "2"]}).json()["body"]["columns"][2]["allowed"] == ["1.5", "2"]
    late = save(api, stream, 1, status={"required": True})
    assert late.status_code == 409 and "meantime" in late.json()["detail"]
    versions = api.asks("GET", f"/contracts/{first['contract_id']}/versions").json()
    assert [v["number"] for v in versions] == [2, 1] and versions[1]["body"]["columns"][2]["allowed"] is None


def test_what_a_writer_gets(api, orders, world):
    conn, stream = orders
    assert api.asks("GET", f"/internal/contracts/{conn.connection_id}").json()["tables"] == {}
    save(api, stream, status={"allowed": ["new", "paid"], "action": "aside"}, amount={"allowed": ["1"], "required": True}, body={"on_rows": "hold", "on_schema": "hold"})
    good = schema(world, conn, COLUMNS + [{"name": "extra", "type": "string"}])
    bad = schema(world, conn, COLUMNS[:2])
    table = api.asks("GET", f"/internal/contracts/{conn.connection_id}").json()["tables"]["shop.orders"]
    assert table["rules"] == [
        {"id": "required:id", "column": "id", "check": "required", "action": "hold"},
        {"id": "allowed:status", "column": "status", "check": "allowed", "action": "aside", "values": ["new", "paid"], "number": False},
        {"id": "required:amount", "column": "amount", "check": "required", "action": "hold"},
        {"id": "allowed:amount", "column": "amount", "check": "allowed", "action": "hold", "values": ["1"], "number": True}]
    assert table["schemas"][str(good.schema_id)] is True and table["schemas"][str(bad.schema_id)] is False


def test_reports_are_counted_and_tell_the_owner(api, db, orders, world):
    from tests.test_platform.test_lineage import person
    conn, stream = orders
    made = save(api, stream, status={"required": True}).json()
    api.asks("PUT", "/lineage/owners", json={"table_ref": "shop.orders", "user_id": str(person(db, world))})
    one = {"contract_id": made["contract_id"], "number": 1, "rows": 100, "broken": {"required:status": 3}}
    report(api, conn, checked=[one])
    report(api, conn, checked=[one, {**one, "contract_id": str(uuid.uuid4())}])
    seen = api.asks("GET", f"/contracts/{made['contract_id']}").json()
    assert (seen["checked_rows"], seen["writer"]) == (200, "current")
    assert [(b["text"], b["rows"]) for b in seen["broken_rows"]] == [("status is empty", 6)]
    alert, = alerts(db, "contract_rows")
    assert "status is empty in 6 rows" in alert.message and "Responsible: Kim Lee" in alert.message
    db.query(DataContractCount).update({"last_at": datetime.now(timezone.utc) - timedelta(hours=25)})
    contracts_watch.tick(db)
    assert alerts(db, "contract_rows") == []
    save(api, stream, 1, status={"required": False})
    assert api.asks("GET", f"/contracts/{made['contract_id']}").json()["writer"] == "older"
    db.query(ContractReader).update({"seen_at": datetime.now(timezone.utc) - timedelta(minutes=10)})
    db.commit()
    assert api.asks("GET", f"/contracts/{made['contract_id']}").json()["writer"] == "silent"


def test_a_table_that_waits_goes_on_when_somebody_decides(api, db, orders):
    conn, stream = orders
    made = save(api, stream, status={"allowed": ["new"], "action": "hold"}).json()
    wait = {"contract_id": made["contract_id"], "rule_id": "allowed:status", "rows": 4}
    report(api, conn, waiting=[wait])
    since = api.asks("GET", "/contracts").json()[0]["waiting"][0]["since"]
    report(api, conn, waiting=[wait])
    seen, = api.asks("GET", "/contracts").json()
    assert seen["waiting"][0] == {"rule_id": "allowed:status", "text": "status has a value that is not allowed", "rows": 4, "since": since}
    alert, = alerts(db, "contract_waits")
    assert alert.severity == "critical" and "Nobody is named" in alert.message
    path = f"/contracts/{made['contract_id']}/decide"
    assert api.asks("POST", path, json={"rule_id": "allowed:status", "action": "accept", "expected_number": 1}).status_code == 422
    after = api.asks("POST", path, json={"rule_id": "allowed:status", "action": "aside", "expected_number": 1}).json()
    assert after["number"] == 2 and after["body"]["columns"][1]["action"] == "aside"
    report(api, conn)
    assert alerts(db, "contract_waits") == [] and api.asks("GET", "/contracts").json()[0]["waiting"] == []


def test_changed_columns(api, db, orders, world):
    conn, stream = orders
    changed = [COLUMNS[0], {"name": "status", "type": "int", "nullable": True}]
    made = save(api, stream).json()
    assert breaks(db, conn, stream, changed, ["id"]) == []  # it only warns
    save(api, stream, 1, body={"on_schema": "hold"})
    texts = breaks(db, conn, stream, changed, ["id", "status"])
    assert [t.split(" The data contract")[0] for t in texts] == [
        "The column status is now int, agreed is string.", "The column amount is gone.", "The key is now id, status, agreed is id."]
    assert breaks(db, conn, stream, COLUMNS + [{"name": "new", "type": "int"}], ["id"]) == []
    schema(world, conn, changed)
    contracts_watch.tick(db)
    assert "amount is gone" in alerts(db, "contract_columns")[0].message
    after = api.asks("POST", f"/contracts/{made['contract_id']}/decide", json={"rule_id": "schema", "action": "accept", "expected_number": 2}).json()
    assert [(c["name"], c["type"]) for c in after["body"]["columns"]] == [("id", "long"), ("status", "int")] and after["columns_differ"] == []
    contracts_watch.tick(db)
    assert alerts(db) == [] and breaks(db, conn, stream, changed, ["id"]) == []


def test_a_late_copy(api, db, orders, monkeypatch):
    from app.services.alerts import measure
    conn, stream = orders
    made = save(api, stream, body={"fresh_minutes": 15}).json()
    now = {"replication_lag_seconds": 60 * 20, "minutes_since_worker_reported": 1.0}
    monkeypatch.setattr(measure, "value", lambda _db, metric, _conn: now[metric])
    contracts_watch.tick(db)
    assert "20 minutes behind" in alerts(db, "contract_late")[0].message
    assert api.asks("GET", f"/contracts/{made['contract_id']}").json()["behind_minutes"] == 20
    now.update(replication_lag_seconds=None, minutes_since_worker_reported=None)
    contracts_watch.tick(db)
    assert len(alerts(db, "contract_late")) == 1  # not measured is not fine
    now.update(replication_lag_seconds=0)
    contracts_watch.tick(db)
    assert alerts(db, "contract_late") == []


def test_removed_with_its_alerts(api, db, orders):
    conn, stream = orders
    made = save(api, stream, status={"action": "hold", "required": True}).json()
    report(api, conn, waiting=[{"contract_id": made["contract_id"], "rule_id": "required:status", "rows": 1}])
    assert api.asks("DELETE", f"/contracts/{made['contract_id']}").status_code == 204
    contracts_watch.tick(db)
    assert alerts(db) == [] and api.asks("GET", "/contracts").json() == []


def test_other_customers(api, db, orders):
    conn, stream = orders
    made = save(api, stream).json()
    conn.bank_id = uuid.uuid4()
    db.commit()
    assert api.asks("GET", "/contracts").json() == []
    for method, path in (("GET", f"/contracts/{made['contract_id']}"), ("GET", f"/contracts/for-table/{stream.stream_id}"),
                         ("DELETE", f"/contracts/{made['contract_id']}"), ("GET", f"/contracts/{made['contract_id']}/export")):
        assert api.asks(method, path).status_code == 404


def test_export(api, db, orders, world):
    from tests.test_platform.test_lineage import tag
    _, stream = orders
    tag(world, "shop.orders", "status")
    made = save(api, stream, status={"allowed": ["new"], "action": "aside"}, body={"fresh_minutes": 30, "description": "Orders"}).json()
    answer = api.asks("GET", f"/contracts/{made['contract_id']}/export")
    doc = yaml.safe_load(answer.text)
    # Required, and nothing else is allowed, in odcs-json-schema-v3.1.0.json.
    assert {"version", "apiVersion", "kind", "id", "status"} <= doc.keys() <= {"version", "apiVersion", "kind", "id", "status", "name", "schema", "description",
                                                                             "slaProperties", "team", "customProperties"}
    table, = doc["schema"]
    status = table["properties"][1]
    assert (doc["apiVersion"], doc["version"], table["physicalName"]) == ("v3.1.0", "1.0.0", "shop.orders")
    assert status["quality"] == [{"metric": "invalidValues", "arguments": {"validValues": ["new"]}, "mustBe": 0, "severity": "error"}]
    assert status["tags"] == ["personal"] and table["properties"][0]["primaryKeyPosition"] == 1
    assert doc["slaProperties"][0] == {"property": "latency", "value": 30, "unit": "minutes", "element": "orders"}
    assert api.asks("GET", f"/contracts/{made['contract_id']}/export", params={"number": 9}).status_code == 404


def test_names_compare_without_case():
    body = Body(columns=[{"name": "ID", "type": "long"}], keys=["id"]).model_dump()
    assert schema_breaks(body, [{"name": "id", "type": "long"}], ["Id"]) == []


def test_older_columns_do_not_hold_what_still_waits(api, orders, world):
    conn, stream = orders
    save(api, stream, body={"on_schema": "hold"})
    old = schema(world, conn, COLUMNS[:2])
    schemas = lambda: api.asks("GET", f"/internal/contracts/{conn.connection_id}").json()["tables"]["shop.orders"]["schemas"]  # noqa: E731
    assert schemas()[str(old.schema_id)] is False
    new = schema(world, conn, COLUMNS + [{"name": "more", "type": "string"}])
    assert schemas()[str(old.schema_id)] is True and schemas()[str(new.schema_id)] is True
    last = schema(world, conn, COLUMNS[:1])
    assert schemas()[str(last.schema_id)] is False


def test_the_capture_side_asks_and_a_decision_counts_for_the_writer_too(worker, api, db, orders, world):
    """The call of the capture worker for every new list of columns."""
    conn, stream = orders
    save(api, stream, body={"on_schema": "hold"})

    def register(columns):
        return api.asks("POST", "/internal/table-schemas", json={"connection_id": str(conn.connection_id), "source_schema": "src", "source_table": "orders", "columns": columns,
                                                                 "primary_keys": ["id"]})
    assert register(COLUMNS).status_code == 200
    changed = [COLUMNS[0], {"name": "status", "type": "int", "nullable": True}, COLUMNS[2]]
    held = register(changed)
    assert held.status_code == 423 and "status is now int, agreed is string" in held.json()["detail"]
    waiting, = api.asks("GET", f"/capture/connections/{conn.connection_id}/holds").json()
    assert [c["kind"] for c in waiting["changes"]] == ["contract"]
    assert api.asks("POST", f"/capture/connections/{conn.connection_id}/holds/{waiting['hold_id']}", json={"decision": "continue"}).status_code == 200
    answer = register(changed)
    assert answer.status_code == 200, answer.text
    schemas = api.asks("GET", f"/internal/contracts/{conn.connection_id}").json()["tables"]["shop.orders"]["schemas"]
    assert schemas[str(answer.json()["schema_id"])] is True  # nobody has to decide twice
    contracts_watch.tick(db)
    assert "status is now int" in alerts(db, "contract_columns")[0].message  # but it is still not as agreed


def test_a_contract_that_only_warns_does_not_stop_the_source(worker, api, orders):
    conn, stream = orders
    save(api, stream)
    assert api.asks("POST", "/internal/table-schemas", json={"connection_id": str(conn.connection_id), "source_schema": "src", "source_table": "orders",
                                                             "columns": COLUMNS[:1], "primary_keys": ["id"]}).status_code == 200
