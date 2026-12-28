"""Rows that point at nothing: found from a foreign key and from names, waited for, alerted, and in the lake."""
from datetime import datetime, timedelta, timezone
from uuid import uuid4

import psycopg2
import pyarrow as pa
import pytest

from app.models.connection import Stream
from app.models.system import Alert
from app.models.table_watch import TableCheck, TableLink
from app.services.alerts import defaults, rules
from app.services.platform import contracts_body, contracts_store, contracts_watch
from app.services.table_watch import copies, links_read, rounds

from .test_table_watch import look, pair, server  # noqa: F401

API = "/api/v1"
CONNECT = psycopg2.connect


@pytest.fixture
def shop(server, pair, db_session):  # noqa: F811
    """orders point at customers, and at couriers by a foreign key."""
    cur = server[0]
    for schema in ("watch_from", "watch_to"):
        cur.execute(f"CREATE TABLE {schema}.customers (id bigint PRIMARY KEY); CREATE TABLE {schema}.couriers (code int PRIMARY KEY)")
        cur.execute(f"INSERT INTO {schema}.customers SELECT generate_series(1, 5); INSERT INTO {schema}.couriers VALUES (1)")
        cur.execute(f"ALTER TABLE {schema}.orders ADD customer_id int, ADD sent_by int; UPDATE {schema}.orders SET customer_id = 1 + id % 5, sent_by = 1")
    cur.execute("ALTER TABLE watch_from.orders ADD FOREIGN KEY (sent_by) REFERENCES watch_from.couriers (code)")
    cur.execute("UPDATE watch_to.orders SET customer_id = 77 WHERE id <= 4; UPDATE watch_to.orders SET customer_id = NULL WHERE id = 9")
    for name, keys in (("customers", ["id"]), ("couriers", ["code"])):
        db_session.add(Stream(connection_id=pair.connection_id, stream_name=name, sync_mode="cdc", source_schema_name="watch_from",
                              source_table_name=name, destination_schema_name="watch_to", destination_table_name=name, primary_keys=keys))
    from app.models.platform import TableSchema
    db_session.add(TableSchema(bank_id=pair.bank_id, connection_id=pair.connection_id, source_schema="watch_from", source_table="orders",
                               fingerprint="1", primary_keys=["id"], columns=[{"name": n, "type": "int"} for n in ("id", "customer_id", "sent_by")]))
    db_session.commit()
    return pair


def watch(db, conn):
    for check in db.query(TableCheck).filter_by(connection_id=conn.connection_id):
        check.updated_at = datetime.now(timezone.utc) - timedelta(minutes=6)
    for link in db.query(TableLink).filter_by(connection_id=conn.connection_id):
        if link.checked_at:
            link.checked_at -= timedelta(hours=2)
    db.commit()
    rounds.look(db, rounds._load(db, conn.connection_id), float("inf"))
    db.expire_all()
    return {(link.parent_table, link.child_columns[0]): link for link in db.query(TableLink).filter_by(connection_id=conn.connection_id)}


def test_rows_that_point_at_nothing_are_counted_after_they_had_time_to_arrive(made_up_servers, shop, client, admin_headers, db_session,
                                                                              sample_tenant, sent, monkeypatch):
    monkeypatch.setattr("psycopg2.connect", CONNECT)
    db, base = db_session, f"{API}/connections/{shop.connection_id}/table-checks"
    assert watch(db, shop) == {}, "off until somebody switches it on"
    assert client.put(f"{base}/limits", json={"source_table": "watch_from.orders", "check_links": True}, headers=admin_headers).status_code == 204

    found = watch(db, shop)
    courier, customer = found[("watch_from.couriers", "sent_by")], found[("watch_from.customers", "customer_id")]
    assert (courier.origin, courier.state, customer.origin, customer.state) == ("source", "checked", "name", "proposed")
    assert customer.problem is None and customer.orphan_rows == 0 and len(customer.waiting) == 1, "the rows may still arrive"
    assert "77" not in str(customer.waiting)

    for value, since in customer.waiting.items():
        customer.waiting = {value: (datetime.now(timezone.utc) - timedelta(hours=2)).isoformat()}
    db.commit()
    customer = watch(db, shop)[("watch_from.customers", "customer_id")]
    assert customer.orphan_rows == 4 and customer.examples == ["77"]

    defaults.ensure(db)

    def alert(kind):
        db.expire_all()
        for _ in range(2):
            for rule in db.query(rules.AlertRule).filter_by(sub_tenant_id=sample_tenant, default_key="broken_links"):
                rule.evaluation_window_minutes = 0
                db.flush()
                rules.evaluate(db, rule)
            db.commit()
        return db.query(Alert).filter_by(connection_id=shop.connection_id, alert_type=kind, resolved=False).first()

    assert alert("tables_broken_links") is None, "a guessed link raises nothing until a person says it is one"
    url = f"{base}/links/{customer.table_link_id}"
    assert client.put(url, json={"state": "checked"}, headers=admin_headers).status_code == 204
    watch(db, shop)
    assert "watch_from.orders.customer_id: 4 rows point at no row of watch_from.customers" in alert("tables_broken_links").message

    stream = db.query(Stream).filter_by(connection_id=shop.connection_id, source_table_name="orders").one()
    contracts_store.save(db, db.get(type(shop), shop.connection_id), stream, contracts_body.Body(columns=[{"name": "id"}], links_hold=True),
                         by=uuid4())
    db.commit()
    contracts_watch.tick(db)
    assert db.query(Alert).filter_by(alert_type="contract_links", resolved=False).count() == 1

    shown = next(t for t in client.get(base, headers=admin_headers).json()["tables"] if t["source_table"] == "watch_from.orders")
    assert {x["parent_table"] for x in shown["links"]} == {"watch_from.customers", "watch_from.couriers"} and shown["check_links"]

    assert client.put(url, json={"state": "refused"}, headers=admin_headers).status_code == 204
    watch(db, shop)
    contracts_watch.tick(db)
    assert alert("tables_broken_links") is None and db.query(Alert).filter_by(alert_type="contract_links", resolved=False).count() == 0

    person = {"child_table": "watch_from.orders", "child_columns": ["id"], "parent_table": "watch_from.customers", "parent_columns": ["id"]}
    assert client.post(f"{base}/links", json=person, headers=admin_headers).status_code == 204
    assert watch(db, shop)[("watch_from.customers", "id")].origin == "person"
    assert client.post(f"{base}/links", json={**person, "parent_table": "watch_from.nothing"}, headers=admin_headers).status_code == 404


def test_rows_that_point_at_nothing_in_a_lake(tmp_path, monkeypatch):
    from pyiceberg.catalog.sql import SqlCatalog

    catalog = SqlCatalog("test", uri=f"sqlite:///{tmp_path}/catalog.db", warehouse=f"file://{tmp_path}")
    catalog.create_namespace("dw")
    parents = pa.table({"id": pa.array([1, 2, 3], pa.int64())})
    children = pa.table({"Customer_ID": pa.array([1, 2, 9, 9, None, 8], pa.int32()), "note": ["a"] * 6})
    for name, data in (("dw.customers", parents), ("dw.orders", children)):
        catalog.create_table(name, data.schema).append(data)
    copy = copies.Lake(catalog)
    looked, found = links_read.missing(copy, "dw.orders", ["customer_id"], "dw.customers", ["id"])
    assert looked == 5 and found == {(9,): 2, (8,): 1}
    with pytest.raises(copies.CannotRead, match="cannot be compared"):
        links_read.missing(copy, "dw.orders", ["note"], "dw.customers", ["id"])
    monkeypatch.setattr(links_read, "MOST_ROWS", 4)
    with pytest.raises(copies.CannotRead, match="more than 4 rows"):
        links_read.missing(copy, "dw.orders", ["customer_id"], "dw.customers", ["id"])
