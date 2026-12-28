"""Who sees what: by customer and part, by permission, and without a sign-in."""
from types import SimpleNamespace
from uuid import uuid4

import pytest
from fastapi import HTTPException

from app.api import internal
from app.auth.scope import beside, in_reach, may_open, of_customer, of_part
from app.config import settings
from app.models.connection import Connection, Stream
from app.models.source_destination import Source
from app.services.platform import connect_tables
from tests.test_customers.test_every_route import person  # noqa: F401

A, B, NORTH, SOUTH = (uuid4() for _ in range(4))
PLACES = [(None, None), (None, NORTH), (A, None), (A, NORTH), (A, SOUTH), (B, None), (B, NORTH)]


def who(bank, sub, superuser=False, own=False):
    return SimpleNamespace(bank_id=bank, sub_tenant_id=sub, is_superuser=superuser, of_installation=own)


@pytest.fixture
def rows(db_session, make_source, mysql_source_connector):
    return {make_source(mysql_source_connector, source_name=f"s{i}", bank_id=bank, sub_tenant_id=sub).source_id: (bank, sub)
            for i, (bank, sub) in enumerate(PLACES)}


@pytest.mark.parametrize("user, reach, customer, part", [
    (who(A, None), [(A, None)], [(A, None), (A, NORTH), (A, SOUTH)], [(A, None)]),
    (who(A, NORTH), [(A, NORTH)], [(A, None), (A, NORTH), (A, SOUTH)], [(A, NORTH)]),
    (who(B, None), [(B, None)], [(B, None), (B, NORTH)], [(B, None)]),
    (who(None, None), [], [], []),
    (who(None, NORTH), [], [], []),
    (who(None, None, own=True), [(None, None)], [(None, None), (None, NORTH)], [(None, None)]),
    (who(None, None, True), PLACES, [(None, None), (None, NORTH)], [(None, None)]),
    (who(A, NORTH, True), PLACES, [(A, None), (A, NORTH), (A, SOUTH)], [(A, NORTH)]),
])
def test_filters(db_session, rows, user, reach, customer, part):
    def seen(condition):
        return sorted((rows[key] for (key,) in db_session.query(Source.source_id).filter(Source.source_id.in_(rows), condition)), key=str)

    assert seen(in_reach(Source, user)) == sorted(reach, key=str)
    assert seen(of_customer(Source, user)) == sorted(customer, key=str)
    assert seen(of_part(Source, user)) == sorted(part, key=str)
    assert sorted((p for p in PLACES if may_open(who(*p), user)), key=str) == sorted(reach, key=str), "the same for a row in hand"
    assert seen(beside(Source, None, None)) == [(None, None)]


def test_names_are_free_for_each_customer(client, person, mysql_source_connector):
    body = {"source_name": "Orders", "connector_definition_id": str(mysql_source_connector.connector_id), "connector_version": "1.0.0", "host": "db",
            "port": 3306, "database_name": "shop", "username": "u", "password": "canary-pass"}
    first, second = person(bank=uuid4()), person(bank=uuid4())
    assert [client.post("/api/v1/sources", json=body, headers=h).status_code for h in (first, second, first)] == [201, 201, 400]
    assert client.get("/api/v1/sources", headers=second).json()["total"] == 1


def test_a_connection_of_a_superuser_belongs_to_whom_its_source_belongs(client, person, make_source, make_destination, mysql_source_connector,
                                                                         postgres_dest_connector, db_session):
    source, target = make_source(mysql_source_connector), make_destination(postgres_dest_connector)
    made = client.post("/api/v1/connections", headers=person(bank=uuid4(), superuser=True), json={
        "connection_name": "By the superuser", "source_id": str(source.source_id), "destination_id": str(target.destination_id)})
    assert made.status_code == 201, made.text
    row = db_session.get(Connection, made.json()["connection_id"])
    assert (row.bank_id, row.sub_tenant_id) == (source.bank_id, source.sub_tenant_id)


LISTS = ["/platform/evidence", "/access/decisions", "/cost/decisions", "/cost/refusals", "/privacy/ledger-export", "/access/log"]


@pytest.mark.parametrize("path", LISTS)
def test_who_was_refused_what_is_not_for_everybody(client, person, db_session, path):
    from app.models.auth import Role, User
    bank = uuid4()
    everything = person(bank=bank)
    assert client.get(f"/api/v1{path}", headers=everything).status_code == 200
    db_session.query(User).filter(User.bank_id == bank).one().roles = [Role(role_name=f"r-{uuid4()}", display_name="Looks only", role_level="viewer")]
    db_session.commit()
    refused = client.get(f"/api/v1{path}", headers=everything)
    assert refused.status_code == 403 and refused.json()["detail"] == "Permission required: platform:write"


def test_health_says_nothing_to_strangers(client, superuser_headers):
    assert client.get("/api/v1/monitoring/health").json().keys() == {"status"}
    assert client.get("/api/v1/monitoring/health", headers={"Authorization": "Bearer nonsense"}).json().keys() == {"status"}
    assert "sink_metrics" in client.get("/api/v1/monitoring/health", headers=superuser_headers).json()


@pytest.mark.parametrize("given", ["", "canary-secre", "canary-secret-", "canarÿ-secret"])
def test_worker_secret(monkeypatch, given):
    monkeypatch.setattr(settings, "WORKER_SHARED_SECRET", "canary-secret")
    assert internal._verify_worker_token("canary-secret")
    with pytest.raises(HTTPException):
        internal._verify_worker_token(given)


@pytest.mark.parametrize("status", ["active", "draft"])
def test_which_tables_another_customer_copies_is_not_said(db_session, make_source, make_destination, make_connector, mysql_source_connector, status):
    warehouse = make_connector("destination", "snowflake")
    pairs = []
    for name, bank in (("Theirs", A), ("Mine", B), ("Mine too", B)):
        source = make_source(mysql_source_connector, bank_id=bank, sub_tenant_id=None, source_name=name)
        target = make_destination(warehouse, bank_id=bank, sub_tenant_id=None, destination_name=name, connection_config={"namespace": "dw"})
        conn = Connection(connection_name=name, source_id=source.source_id, destination_id=target.destination_id, sync_mode="cdc", sync_type="CDC",
                          status="active" if name == "Theirs" else status, bank_id=bank)
        db_session.add(conn)
        db_session.flush()
        db_session.add(Stream(connection_id=conn.connection_id, stream_name="t", source_table_name="orders", destination_table_name="orders", sync_mode="cdc", is_enabled=True))
        db_session.commit()
        pairs.append(conn)
        if name == "Mine":
            with pytest.MonkeyPatch.context() as patch:
                patch.setattr(connect_tables, "place", lambda dest: ("one", "warehouse"))
                if status == "draft":
                    assert connect_tables.shared_with(db_session, conn, who(B, None)) == []
                    return
                with pytest.raises(HTTPException) as refused:
                    connect_tables.refuse_shared(db_session, conn, who(B, None))
                assert refused.value.status_code == 409 and "cannot be used at this destination" in refused.value.detail
                assert "nother connection" not in refused.value.detail and "fills" not in refused.value.detail
    with pytest.MonkeyPatch.context() as patch:
        patch.setattr(connect_tables, "place", lambda dest: ("one", "warehouse"))
        with pytest.raises(HTTPException) as refused:
            connect_tables.refuse_shared(db_session, pairs[2], who(B, None))
        assert "The connection 'Mine' already fills" in refused.value.detail, "one's own connection is named"


def test_a_table_rule_names_only_own_connections(client, person, sample_source, make_destination, postgres_dest_connector):
    target = make_destination(postgres_dest_connector, sub_tenant_id=None, bank_id=A)
    body = {"table_ref": "dw.orders", "destination_id": str(target.destination_id)}
    assert client.put("/api/v1/platform/table-rules", json=body, headers=person(bank=B)).status_code == 404
    assert client.put("/api/v1/platform/table-rules", json=body, headers=person(bank=A)).status_code == 200
