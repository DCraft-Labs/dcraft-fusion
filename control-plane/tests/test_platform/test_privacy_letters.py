"""Letters of every writer lose the erased person and nobody else. Needs a Redis that may be emptied:
PLATFORM_TEST_REDIS_URL=redis://127.0.0.1:26379/9"""
import json
import os
import uuid
from types import SimpleNamespace

import pytest
import redis

from app.config import settings
from app.services.platform import privacy_letters, privacy_letters_other as other

URL = os.getenv("PLATFORM_TEST_REDIS_URL")
ADA = "ada@x.io"


def message(*rows, table="People"):
    return json.dumps({"format": 2, "type": "cdc_transform", "dest_schema": "Sales", "dest_table": table,
                       "events": [{"op": "UPDATE", "pos": "7", "pk": {"id": i}, "after": {"id": i, "mail": m}} for i, m in rows]})


def row(values, columns=("id", "mail"), key=(1,)):
    return json.dumps({"table": "sales.people", "columns": [{"name": c, "type": "string"} for c in columns],
                       "row": {"Key": list(key), "Values": values, "Delete": False, "TS": 7, "Epoch": 7, "Pos": "7"}})


def test_one_row_is_found_by_its_column():
    clean = privacy_letters.clean_message
    assert clean(row([1, " ADA@x.io"]), ADA, "mail") == (None, 1, True)
    kept = row([7, "bob"])  # the person is "7", and so are a key, a time and a position
    assert clean(kept, "7", "mail") == (kept, 0, True)
    assert clean(row([1, ADA], columns=("id", "e_mail")), ADA, "mail", "e_mail") == (None, 1, True)  # as it is stored
    assert clean(row([1, ADA]), ADA, None) == (None, 1, False)  # the column is not known
    assert clean(row(None, key=(ADA,)), ADA, "mail") == (None, 1, False)  # a delete holds only the key


@pytest.fixture
def client(monkeypatch):
    if not URL:
        pytest.skip("PLATFORM_TEST_REDIS_URL is not set")
    monkeypatch.setattr(settings, "REDIS_URL", URL)
    c = redis.from_url(URL)
    c.flushdb()
    yield c
    c.flushdb()
    c.close()


def test_letters_of_all_writers(db, world, client):
    conns = [str(world.connect(world.destination(k, {"connect": {}} if k == "clickhouse" else {})).connection_id) for k in ("iceberg", "clickhouse", "postgres")]
    lake, connect, pg = conns
    world.person_key("mail")
    stranger = str(uuid.uuid4())
    client.xadd(f"fusion:sink:dead:{lake}", {"task": message((1, ADA), (2, "bob")), "table": "sales.people", "reason": "x"})
    client.xadd(other.CONNECT + connect, {"task": message((1, ADA), (2, "bob")), "table": "sales.people", "reason": "x"})
    client.xadd(other.CONNECT + connect, {"task": row([1, ADA]), "table": "sales.people", "reason": f"bad value {ADA}"})
    client.xadd(other.CONNECT + connect, {"task": row([2, "bob"]), "table": "sales.people", "reason": "x"})
    def entry(conn, payload, kind="cdc_transform", reason="x"):
        client.lpush(other.TRANSFORMS, json.dumps({"task_id": "t", "connection_id": conn, "type": kind, "reason": reason, "payload": payload}))
    load = json.dumps({"type": "initial_load", "source_table": "People", "username": ADA})
    entry(pg, message((1, ADA)))
    entry(stranger, message((1, ADA)))
    entry(pg, load, "initial_load")
    for n in range(120):  # more than one page
        entry(pg, message((1, ADA), (2, f"bob{n}")), reason=f"refused {ADA}" if n == 5 else "x")
    client.lpush(other.TRANSFORMS, "not json")

    plan = {"tables": {"k": {"table_ref": "sales.people", "person_key": "mail"}}}
    req = SimpleNamespace(bank_id=world.bank)
    calls = 1
    while not privacy_letters.sweep(db, req, plan, "Ada@X.io"):
        calls += 1
        assert calls < 50
    ours = [e for e in map(bytes.decode, client.lrange(other.TRANSFORMS, 0, -1)) if stranger not in e]
    assert len(ours) == 122 and [e for e in ours if ADA in e] == [e for e in ours if '"initial_load"' in e]
    assert client.llen(other.TRANSFORMS) == 123 and all(f"bob{n}" in "".join(ours) for n in range(120))
    assert ADA.encode() in b"".join(e for e in client.lrange(other.TRANSFORMS, 0, -1) if stranger.encode() in e)
    for key, letters in ((f"fusion:sink:dead:{lake}", 1), (other.CONNECT + connect, 2)):
        left = client.xrange(key)
        assert len(left) == letters and ADA not in str(left) and "bob" in str(left)
    assert plan["letters"]["letters_deleted"] == 2 and plan["letters"]["rows"] == 124 and plan["letters"]["uncertain"] == 0
    assert plan["sweep"] is None and ADA not in json.dumps(plan)


def test_it_goes_on_where_it_stopped(db, world, client, monkeypatch):
    pg = str(world.connect(world.destination("postgres")).connection_id)
    world.person_key("mail")
    for n in range(5):
        client.lpush(other.TRANSFORMS, json.dumps({"connection_id": pg, "type": "cdc_transform", "payload": message((n, ADA), (9, "bob"))}))
    monkeypatch.setattr(privacy_letters, "STEP_SECONDS", -1.0)
    plan, req, calls = {"tables": {"k": {"table_ref": "sales.people", "person_key": "mail"}}}, SimpleNamespace(bank_id=world.bank), 1
    while not privacy_letters.sweep(db, req, plan, ADA):
        plan, calls = json.loads(json.dumps(plan)), calls + 1  # as it is stored between two calls
        client.lpush(other.TRANSFORMS, json.dumps({"connection_id": "x", "payload": "{}"})) if calls < 4 else None
        assert calls < 30
    assert calls > 4 and ADA not in str(client.lrange(other.TRANSFORMS, 0, -1)) and plan["letters"]["rows"] == 5


def test_other_rows_of_a_letter_can_still_be_sent_again(db, world, client):
    conn = str(world.connect(world.destination("clickhouse", {"connect": {}})).connection_id)
    world.person_key("mail")
    dead, waiting = other.CONNECT + conn, f"fusion:connect:waiting:{conn}:sales.people"

    def letter(rows, keys):
        made = client.xadd(dead, {"task": message(*rows), "table": "sales.people", "reason": "x", "entry": "5-0", "keys": json.dumps(keys)}).decode()
        for k in keys:
            client.hset(waiting, k, f"{made} 5-0")
        return made
    letter([(1, ADA)], ["k1"])
    mixed = letter([(2, "bob"), (3, ADA), (4, "carl"), (5, "dora")], ["k2", "k3", "k4", "k5"])
    client.hset(waiting, "k5", "9-9 8-0")  # a later letter has the newest value of this one
    untouched = letter([(6, "emil")], ["k6"])
    odd = letter([(7, "fred"), (8, ADA)], ["k7"])  # not one key for each change
    plan = {"tables": {"k": {"table_ref": "sales.people", "person_key": "mail"}}}
    while not privacy_letters.sweep(db, SimpleNamespace(bank_id=world.bank), plan, ADA):
        pass
    left = {json.loads(f[b"task"])["events"][0]["pk"]["id"]: (i.decode(), json.loads(f[b"keys"]), f[b"entry"]) for i, f in client.xrange(dead)}
    now = {k.decode(): v.decode() for k, v in client.hgetall(waiting).items()}
    assert sorted(left) == [2, 6, 7] and ADA not in str(client.xrange(dead))
    fresh = left[2][0]
    assert fresh != mixed and left[2][1:] == (["k2", "k4", "k5"], b"5-0")
    assert left[6][0] == untouched and left[7][0] != odd and left[7][1] == []
    assert now == {"k2": f"{fresh} 5-0", "k4": f"{fresh} 5-0", "k5": "9-9 8-0", "k6": f"{untouched} 5-0"}
