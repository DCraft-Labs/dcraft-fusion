"""One key per person through everything that really runs: the backup of a table is unreadable after the erasure, for this person only.

It needs what test_privacy_live.py needs, with a store of the kind clickhouse. The table live_erase.people there is replaced.
"""
import json

import httpx
import pytest

from tests.test_platform.test_privacy_live import ANNA, BERT, LIVE, SCHEMA, Store, _columns, own_engine, running, until  # noqa: F401

STORE = next((s for s in (LIVE or {}).get("stores", []) if s["kind"] == "clickhouse"), None)
pytestmark = pytest.mark.skipif(not STORE, reason="PRIVACY_LIVE_TEST has no ClickHouse")


def test_a_backup_is_unreadable_after_the_erasure(running):  # noqa: F811
    from app.services.platform import connect_settings
    from app.utils.crypto import encrypt_secret
    r, w, store = running, running.world, Store("clickhouse", STORE["look"])
    store.clear()
    config = {k: connect_settings.SEALED + encrypt_secret(v) if k == "password" else v for k, v in STORE["settings"].items()}
    conn = w.connect(w.destination("clickhouse", {"connect": config}), schema=SCHEMA)
    schema_id = w.add(_columns(w, conn)).schema_id
    w.person_key("mail", ref=f"{SCHEMA}.people")
    r.db.commit()
    chosen = r.call("approves", "PUT", "/privacy/encrypted-tables", {"table_ref": f"{SCHEMA}.people", "columns": ["mail", "bio"], "hashed": ["mail"]})
    assert {"mail", "bio"} <= set(chosen["columns"]) and chosen["hashed"] == ["mail"]
    reader = r.call("asks", "POST", "/privacy/key-readers", {"name": "report"})
    r.call("approves", "POST", f"/privacy/key-readers/{reader['key_reader_id']}/approve")

    rows = [(1, ANNA, "annamarker one"), (2, BERT, "bertmarker"), (3, ANNA.lower(), "annamarker two")]
    r.rdb.xadd(f"fusion:connect:stream:{conn.connection_id}", {"task": json.dumps({
        "format": 2, "type": "cdc_transform", "connection_id": str(conn.connection_id), "source_schema": "src", "source_table": "People",
        "dest_schema": SCHEMA, "dest_table": "People", "primary_keys": ["id"], "schema_id": schema_id, "epoch": 1, "safe_pos": [1, 0, 0],
        "snapshot": False, "transform_steps": [], "dest_connector_type": "clickhouse",
        "events": [{"op": "INSERT", "pk": {"id": i}, "pos": [i, 0, 0], "ts": 1, "after": {"id": i, "mail": mail, "bio": bio}} for i, mail, bio in rows]})})
    r.rdb.sadd("fusion:connect:active_connections", str(conn.connection_id))

    def stored(table=None):
        name = table or next(iter(store.names()), None)
        return [json.loads(line) for line in store.ask(f"SELECT * FROM {SCHEMA}.`{name}` ORDER BY id FORMAT JSONEachRow").splitlines()] if name else []

    until(lambda: len(stored()) == 3, f"the rows arrive; the service says: {r.log()[-3000:]}")
    first = stored()
    assert all(row["mail"].startswith("dk1.") and row["bio"].startswith("dk1.") for row in first), first
    assert "marker" not in store.everything() and "example.test" not in store.everything().lower()
    assert first[0]["mail_hash"] == first[2]["mail_hash"] != first[1]["mail_hash"] and first[0]["mail"] != first[2]["mail"]

    def opened(table_rows):
        got = httpx.post(f"{r.base}/api/v1/public/keys/read", headers={"Authorization": f"Bearer {reader['token']}"}, json={"values": [x["bio"] for x in table_rows]}, timeout=30)
        return got.raise_for_status().json()["values"]

    assert opened(first) == ["annamarker one", "bertmarker", "annamarker two"]
    store.save()
    asked = r.call("asks", "POST", "/privacy/erasures", {"person": ANNA, "reason": "ticket 9", "law": "gdpr"})
    one = f"/privacy/erasures/{asked['erasure_request_id']}"
    r.call("approves", "POST", f"{one}/approve")

    def over():
        r.rounds()
        now = r.call("asks", "GET", one)
        return now if now["status"] in ("completed", "failed") else None
    end = until(over, "the erasure is over", 120, 1)
    assert end["status"] == "completed", (end, r.log()[-3000:])
    assert [row["id"] for row in stored("People")] == [2], "what a user reads"
    markers = [row for row in stored() if row["id"] != 2]  # ClickHouse keeps that a row was deleted, and nothing of the person
    assert all(str(row["_cdc_deleted"]) == "1" and not (row["mail"] or row["bio"] or row["mail_hash"]) for row in markers), markers
    backup = stored(next(iter(store.names())) + "_saved")
    assert len(backup) == 3 and opened(backup) == [None, "bertmarker", None], "the backup still has the rows, and nobody can read them"
    keys = r.call("asks", "GET", f"{one}/certificate")
    assert keys["keys"]["destroyed"] == 1 and "unreadable" in {p["state"] for p in keys["places"]["places"]}
    store.clear()
