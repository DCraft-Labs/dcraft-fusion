"""Switching the look at values on: findings from a real copy, the alert, "that is normal", and the data contract."""
from datetime import datetime, timedelta, timezone

import psycopg2
import pytest

from app.models.contracts import DataContract
from app.models.platform import ColumnTag, TableSchema
from app.models.system import Alert
from app.models.table_watch import TableCheck
from app.services.alerts import defaults, rules
from app.services.table_watch import values

API = "/api/v1"
from .test_table_watch import lake, look, pair, server  # noqa: F401

CONNECT = psycopg2.connect  # the source and the copy of this test are the database of the tests


@pytest.fixture
def filled(server, pair, db_session):  # noqa: F811
    cur = server[0]
    for schema in ("watch_from", "watch_to"):
        cur.execute(f"ALTER TABLE {schema}.orders ADD COLUMN age int, ADD COLUMN state text, ADD COLUMN code text")
        cur.execute(f"UPDATE {schema}.orders SET age = CASE WHEN id <= 30 THEN -1 ELSE 20 + id % 40 END, code = 'x@y.example',"
                    " state = CASE WHEN id <= 20 THEN 'Open ' ELSE CASE WHEN id % 2 = 0 THEN 'open' ELSE 'closed' END END,"
                    " email = CASE WHEN id <= 25 THEN '' ELSE 'P' || (id % 3) || '@mail.example' END")
        cur.execute(f"ANALYZE {schema}.orders")
    db_session.add(ColumnTag(bank_id=pair.bank_id, table_ref="watch_to.orders", column_name="state", tag="sensitive"))
    db_session.commit()
    return pair


def test_values_are_looked_at_only_after_somebody_switched_it_on(made_up_servers, filled, client, admin_headers, superuser_headers, db_session,
                                                             sample_tenant, sent, monkeypatch):
    monkeypatch.setattr("psycopg2.connect", CONNECT)
    db, base = db_session, f"{API}/connections/{filled.connection_id}/table-checks"
    check = look(db, filled)
    assert check.value_findings == [] and check.values_at is None
    defaults.ensure(db)

    body = {"source_table": "watch_from.orders", "check_values": True}
    assert client.put(f"{base}/limits", json=body, headers=admin_headers).status_code == 204
    check = look(db, filled)
    assert check.values_problem is None
    found = {(f["column"], f["kind"]): f for f in check.value_findings}
    assert set(found) >= {("age", "sentinel"), ("email", "empty_text"), ("state", "spellings")}, found
    assert found[("age", "sentinel")]["rows"] == 30
    # email by its name, state by its tag: nothing of their values is kept
    assert found[("state", "spellings")]["hidden"] and found[("state", "spellings")]["rule"] is None
    assert "@" not in str(check.value_findings)

    def alert():
        db.expire_all()
        for _ in range(2):  # the first round notes since when, the second one raises
            for rule in db.query(rules.AlertRule).filter_by(sub_tenant_id=sample_tenant, default_key="bad_values"):
                rule.evaluation_window_minutes = 0
                db.flush()
                rules.evaluate(db, rule)
            db.commit()
        return db.query(Alert).filter_by(connection_id=filled.connection_id, alert_type="tables_bad_values", resolved=False).first()

    said = alert()
    assert "watch_from.orders.age: 30 of" in said.message and "-1" not in said.message

    shown = client.get(base, headers=admin_headers).json()["tables"][0]
    assert shown["check_values"] is True and len(shown["findings"]) == len(found)
    for column, kind in found:
        assert client.put(f"{base}/values/normal", json={"source_table": "watch_from.orders", "column": column, "kind": kind},
                          headers=admin_headers).status_code == 204
    assert all(f["normal"] for f in client.get(base, headers=admin_headers).json()["tables"][0]["findings"])
    assert alert() is None, "what a person called normal stays quiet"

    rule = {"source_table": "watch_from.orders", "column": "age", "kind": "sentinel"}
    assert client.post(f"{base}/values/rule", json=rule, headers=superuser_headers).status_code == 422, "no columns are known yet"
    db.add(TableSchema(bank_id=filled.bank_id, connection_id=filled.connection_id, source_schema="watch_from", source_table="orders", fingerprint="1",
                       columns=[{"name": "id", "type": "int", "nullable": False}, {"name": "age", "type": "int"}], primary_keys=["id"]))
    db.commit()
    made = client.post(f"{base}/values/rule", json=rule, headers=superuser_headers)
    assert made.status_code == 200, made.text
    contract = db.query(DataContract).filter_by(connection_id=filled.connection_id).one()
    assert next(c for c in contract.body["columns"] if c["name"] == "age")["forbidden"] == ["-1"] and contract.body["on_rows"] == "warn"

    looked = client.post(f"{base}/values/look", json={"source_table": "watch_from.orders"}, headers=admin_headers)
    assert looked.status_code == 200, looked.text
    assert any(f["column"] == "age" and f["normal"] for f in looked.json()["findings"]) and "@mail" not in looked.text

    assert client.put(f"{base}/limits", json={"source_table": "watch_from.orders"}, headers=admin_headers).status_code == 204
    check = look(db, filled)
    assert check.value_findings == [] and check.values_at is None


def test_rows_of_a_lake_table_are_read_from_its_newest_files(lake):  # noqa: F811
    copy, add = lake
    assert copy.rows("dw.orders", 100) == []
    copy.open = {}
    now = datetime.now(timezone.utc).replace(microsecond=0)
    add(300, now - timedelta(days=9), email="old")
    add(40, now, email="")
    got = copy.rows("dw.orders", 30)
    assert len(got) == 30 and {r["email"] for r in got} == {""}
    assert len(copy.rows("dw.orders", 100)) == 100
    assert {(f["column"], f["kind"]) for f in values.judge(copy.rows("dw.orders", 40))} == {("email", "empty_text")}
