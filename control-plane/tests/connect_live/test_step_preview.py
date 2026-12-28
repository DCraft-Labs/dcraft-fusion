"""The preview of transform steps: a real PostgreSQL source, and stand-ins for the programs that write.

The writers have their own tests: transform-worker/tests/test_postgres_preview.py, cdc-sink-go/preview_test.go
and platform-go/internal/connect/sample_test.go.
"""
import json
import os
import re
import threading

import pytest
from sqlalchemy import text

from app.services.platform import connect_settings, step_preview

HASH = {"transforms": [{"type": "mask", "column": "who", "strategy": "hash"}]}


@pytest.fixture
def shop(world, db):
    """A source that is the test database itself, with a table of many types."""
    from app.api.sources import _encrypt_password

    user, password, host, port, name = re.match(r"^postgresql://([^:]+):([^@]+)@([^:]+):(\d+)/(\w+)", os.environ["CONNECT_TEST_DATABASE"]).groups()
    db.execute(text("DROP SCHEMA IF EXISTS shop CASCADE"))
    db.execute(text("""CREATE SCHEMA shop; CREATE DOMAIN shop.money AS numeric(10,2); CREATE TYPE shop.mood AS ENUM ('ok', 'bad');
        CREATE TABLE shop."Or ders" (id bigint, part text, who text, price shop.money, free numeric, ratio double precision, ok boolean, day date, at timestamptz, plain timestamp,
            clock time, raw bytea, doc jsonb, tags int[], m shop.mood, big numeric(50,2), made int GENERATED ALWAYS AS (1) STORED, PRIMARY KEY (part, id));
        INSERT INTO shop."Or ders" VALUES (1, 'a', 'Ann', 1.5, 2.50, 'NaN', true, '2026-01-02', '2026-01-02 03:04:05.5+02', 'infinity', '01:02:03', '\\x00ff', '{"b": 1, "a": [1]}', '{1,2}', 'ok', 3),
            (2, 'a', NULL, NULL, NULL, 0.1, false, '0044-03-15 BC', '2026-01-02 03:04:05+00', '2026-01-02 03:04:05.123456', NULL, NULL, NULL, NULL, NULL, NULL)"""))
    source = world.source()
    source.host, source.port, source.username, source.password_encrypted, source.database_name = host, int(port), user, _encrypt_password(password), name
    db.commit()
    yield source
    db.rollback()
    db.execute(text("DROP SCHEMA shop CASCADE"))
    db.commit()


def ask(api, source, dest, **more):
    return api.post("/connect/preview", json={"source_id": str(source.source_id), "destination_id": str(dest.destination_id), "source_schema_name": "shop",
                                              "source_table_name": "Or ders", **more})


def test_values_as_the_capture_worker_writes_them(shop):
    from app.services.platform import sample_rows

    found = sample_rows.read(shop, "shop", "Or ders", 10, [])
    kinds = {c["name"]: (c["type"], c.get("precision"), c.get("scale")) for c in found.columns}
    assert found.keys == ["part", "id"] and "made" not in kinds
    assert kinds["price"] == ("decimal", 10, 2) and kinds["free"][0] == kinds["big"][0] == kinds["m"][0] == kinds["tags"][0] == kinds["doc"][0] == "string"
    one, two = sorted(found.rows, key=lambda r: r["id"])
    assert one == {"id": 1, "part": "a", "who": "Ann", "price": "1.50", "free": "2.50", "ratio": "NaN", "ok": True, "day": "2026-01-02", "at": "2026-01-02T01:04:05.500000Z",
                   "plain": "infinity", "clock": "01:02:03.000000", "raw": "AP8=", "doc": '{"a": [1], "b": 1}', "tags": "{1,2}", "m": "ok", "big": "3.00"}
    assert two["ratio"] == 0.1 and two["ok"] is False and two["day"] == "0044-03-15 BC" and two["plain"] == "2026-01-02T03:04:05.123456"


def test_a_destination_of_the_connect_service(api, world, shop, monkeypatch):
    asked = []

    def service(path, body):
        asked.append((path, body))
        rows = [{"before": r, "after": {**r, "who": "#", "new": 1}} for r in body["rows"]]
        rows[1] = {"before": body["rows"][1], "after": None, "error": "step 1 does not work"}
        return {"columns_in": [{"name": "id", "type": "long"}, {"name": "who", "type": "string"}, {"name": "price", "type": "decimal(10, 2)"}],
                "columns": [{"name": "id", "type": "long"}, {"name": "who", "type": "string"}, {"name": "price", "type": "double"}, {"name": "new", "type": "int"}], "rows": rows}

    monkeypatch.setattr(connect_settings, "ask", service)
    dest = world.destination("clickhouse", host="ch", database="d", username="u", password="p")
    answer = ask(api, shop, dest, transform_steps=HASH, primary_keys=["part"])
    assert answer.status_code == 200, answer.text
    out = answer.json()
    assert asked[0][0] == "/v1/preview" and asked[0][1]["steps"] == HASH["transforms"] and asked[0][1]["keys"] == ["part"]
    assert {c["name"]: c["change"] for c in out["columns"]} == {"id": "same", "who": "same", "price": "type", "new": "added"}
    assert out["counts"] == {"read": 2, "stored": 1, "set_aside": 1, "changed": 1} and out["rows"][0]["changed"] == ["who", "new"] and answer.headers["cache-control"] == "no-store"
    assert [f["kind"] for f in out["findings"]] == ["set_aside"]
    monkeypatch.setattr(connect_settings, "ask", lambda *_: {"refused": "transform step 1: no"})
    out = ask(api, shop, dest, transform_steps=HASH).json()
    assert out["refused"] == "transform step 1: no" and len(out["rows"]) == 2 and out["counts"]["stored"] == 0


@pytest.mark.parametrize("kind, queue", [("postgresql", "postgres"), ("iceberg", "iceberg")])
def test_writers_behind_redis(api, world, shop, redis_client, monkeypatch, kind, queue):
    dest = world.destination(kind, host="x", snapshot_mode="stream") if kind == "postgresql" else world.destination(kind, catalog_type="rest")

    def writer():
        question = json.loads(redis_client.blpop(f"fusion:preview:{queue}", timeout=10)[1])
        rows = [{"before": r, "after": r} for r in question["rows"]]
        redis_client.rpush(f"fusion:preview:answer:{question['id']}", json.dumps({"columns_in": [], "columns": [], "rows": rows, "children": {"lines": 3}}))

    thread = threading.Thread(target=writer)
    thread.start()
    out = ask(api, shop, dest, primary_keys=["part"]).json()
    thread.join()
    assert [f["kind"] for f in out["findings"]] == ["duplicate_keys", "child_table"] and out["findings"][0]["rows"] == [0] and out["counts"]["stored"] == 1
    monkeypatch.setattr(step_preview, "WAIT", 1)
    answer = ask(api, shop, dest)
    assert answer.status_code == 503 and "did not answer" in answer.json()["detail"]
    assert redis_client.keys("fusion:preview:*") == []  # the rows are not left behind


def test_a_table_of_a_connection(api, world, shop, db, monkeypatch):
    seen = []
    monkeypatch.setattr(step_preview, "run", lambda source, dest, table, steps, limit: seen.append((table, steps, limit)) or {**step_preview._EMPTY, "keys": [], "complete": True})
    dest = world.destination("clickhouse", host="ch", database="d", username="u", password="p")
    made = world.connect(shop, dest, "t")
    assert made.status_code == 201, made.text
    conn = made.json()["connection_id"]
    stream = api.get(f"/connections/{conn}/streams").json()
    stream = (stream if isinstance(stream, list) else stream["streams"])[0]["stream_id"]
    assert api.post("/connect/preview", json={"connection_id": conn, "stream_id": stream, "transform_steps": HASH, "limit": 5}).status_code == 200
    table, steps, limit = seen[0]
    assert (table.schema, table.name, list(table.keys), limit) == ("public", "t", ["id"], 5) and steps == HASH["transforms"]
    assert api.post("/connect/preview", json={"connection_id": conn, "source_table_name": "other"}).status_code == 200 and seen[1][0].name == "other"
    for wrong, code in (({"connection_id": conn}, 422), ({"source_table_name": "t"}, 422), ({"connection_id": conn, "stream_id": conn}, 404), ({"connection_id": stream, "source_table_name": "t"}, 404),
                        ({"connection_id": conn, "source_table_name": "t", "limit": 101}, 422), ({"connection_id": conn, "source_table_name": "t", "transform_steps": {"transforms": "x"}}, 422)):
        assert api.post("/connect/preview", json=wrong).status_code == code, wrong
    assert db.execute(text("select count(*) from audit_logs where action = 'connection.preview_steps'")).scalar() >= 2


def test_what_cannot_be_read(api, world, shop, db):
    dest = world.destination("clickhouse", host="ch", database="d", username="u", password="p")
    assert "no table shop.gone" in ask(api, shop, dest, source_table_name="gone").json()["detail"]
    assert "chosen as its key" in ask(api, shop, dest, primary_keys=["nothing"]).json()["detail"]
    shop.password_encrypted = "broken"
    db.commit()
    answer = ask(api, shop, dest)
    assert answer.status_code == 422 and "did not give a sample" in answer.json()["detail"]


def test_the_steps_get_only_copied_columns_under_their_new_names(api, world, shop, monkeypatch):
    asked = []

    def service(_, body):
        asked.append(body)
        return {"columns_in": [], "columns": [], "rows": [{"before": r, "after": r} for r in body["rows"]]}

    monkeypatch.setattr(connect_settings, "ask", service)
    dest = world.destination("clickhouse", host="ch", database="d", username="u", password="p")
    answer = ask(api, shop, dest, primary_keys=["part", "id"], selected_columns=["part", "id", "price"], column_mapping={"price": "amount"})
    assert answer.status_code == 200, answer.text
    assert [c["name"] for c in asked[0]["columns"]] == ["id", "part", "amount"] and all(set(r) == {"id", "part", "amount"} for r in asked[0]["rows"])
    assert "Ann" not in answer.text
    assert "not copied" in ask(api, shop, dest, primary_keys=["id"], selected_columns=["part"]).json()["detail"]
