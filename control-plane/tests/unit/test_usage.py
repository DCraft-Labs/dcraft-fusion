"""Usage counting of this product, on a real Postgres. Redis is a stand-in that holds what the writers publish."""
import json
import uuid
from datetime import date, datetime, timedelta, timezone
from types import SimpleNamespace

import pytest
from cost_db import needs_db, world  # noqa: F401 - world is a fixture
from fastapi import FastAPI
from fastapi.testclient import TestClient
from sqlalchemy import text

from app.api.platform import usage as routes
from app.auth.dependencies import get_current_user
from app.database import get_db
from app.services.platform import privacy_sign, usage

pytestmark = needs_db
NOON = datetime(2026, 11, 10, 12, 0, 30, tzinfo=timezone.utc)


class Redis:
    """Only what the counter asks for."""

    def __init__(self):
        self.text, self.hashes, self.asked, self.away = {}, {}, [], False

    __enter__ = lambda self: self  # noqa: E731
    __exit__ = lambda self, *_: None  # noqa: E731

    def mget(self, keys):
        if self.away:
            raise ConnectionError("redis://user:secret@host is away")
        return [self.text.get(k) for k in keys]

    def set(self, key, value, ex=None):
        self.text[key] = value

    def pipeline(self, transaction=True):
        self.asked = []
        return self

    def hgetall(self, key):
        self.asked.append(self.hashes.get(key, {}))

    def execute(self):
        return self.asked

    def lake(self, connection, now, minutes):
        """As cdc-sink-go publishes it. ``minutes``: {minutes ago: rows}."""
        self.text[f"fusion:sink:activity:{connection}"] = json.dumps({
            "updated_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"), "tables": [], "commits": [],
            "minutes": [{"t": (now - timedelta(minutes=m)).strftime("%Y-%m-%dT%H:%M:00Z"), "inserts": n, "updates": 0, "deletes": 0}
                        for m, n in sorted(minutes.items(), reverse=True)]})


@pytest.fixture
def product(world, monkeypatch):  # noqa: F811
    world.db.execute(text("""TRUNCATE sources, connections, streams, customers, usage_state, usage_rows, usage_days, usage_reports CASCADE"""))
    world.db.execute(text("DELETE FROM users WHERE username LIKE 'usage-%'"))
    world.db.commit()
    redis = Redis()
    monkeypatch.setattr(usage, "_redis", lambda: redis)
    monkeypatch.setattr(usage, "SessionLocal", world.maker)
    app = FastAPI()
    app.include_router(routes.router, prefix="/usage")

    def session():
        with world.maker() as db:
            yield db

    app.dependency_overrides[get_db] = session
    app.dependency_overrides[get_current_user] = lambda: world.user
    return SimpleNamespace(w=world, redis=redis, http=TestClient(app))


def customer(w, name):
    key = uuid.uuid4()
    w.db.execute(text("INSERT INTO customers (bank_id, name) VALUES (:b, :n)"), {"b": key, "n": name})
    w.db.commit()
    return key


def connection(w, bank_id, tables=1, status="active", created=NOON - timedelta(days=1)):
    target, source, key = w.login("trino", bank_id), uuid.uuid4(), uuid.uuid4()
    w.db.execute(text("""INSERT INTO sources (source_id, source_name, connector_definition_id, connector_version, host, port, database_name,
        username, password_encrypted) SELECT :id, 's', connector_definition_id, '1', 'h', 5432, 'd', 'u', 'x' FROM destinations WHERE destination_id = :d"""),
        {"id": source, "d": target})
    w.db.execute(text("""INSERT INTO connections (connection_id, connection_name, source_id, destination_id, sync_mode, sync_type, status, bank_id, created_at)
        VALUES (:id, 'c', :s, :t, 'cdc', 'REALTIME', :st, :b, :at)"""), {"id": key, "s": source, "t": target, "st": status, "b": bank_id, "at": created})
    for i in range(tables):
        w.db.execute(text("""INSERT INTO streams (connection_id, stream_name, source_table_name, destination_table_name, sync_mode, is_enabled)
            VALUES (:c, :n, :n, :n, 'cdc', :on)"""), {"c": key, "n": f"t{i}", "on": i != 9})
    w.db.commit()
    return key


def on(p, now=NOON - timedelta(hours=2)):
    p.w.db.execute(text("INSERT INTO usage_state (usage_state_id, is_on, since) VALUES (1, true, :at)"), {"at": now})
    p.w.db.commit()


def rounds(p, *times):
    for at in times:
        with p.w.maker() as db:
            usage.count(db, at)


def one(p, bank, month=date(2026, 11, 1)):
    with p.w.maker() as db:
        return next(c for c in usage.customers(db, month) if c["customer_id"] == str(bank))


def test_off_until_switched_on(product):
    with product.w.maker() as db:
        assert usage.count(db, NOON) is False
    assert product.w.all("SELECT 1 FROM usage_days") == []
    assert product.http.put("/usage/counting", json={"on": True}).status_code == 204
    assert product.http.get("/usage").json()["on"] is True
    assert product.http.put("/usage/counting", json={"on": False}).status_code == 204
    assert [(e.kind, json.loads(e.body)["on"]) for e in product.w.evidence()] == [("usage_counting", True), ("usage_counting", False)]


def test_each_minute_is_counted_once_and_gaps_are_told(product):
    bank = customer(product.w, "Bank A")
    c = connection(product.w, bank)
    on(product)
    product.redis.lake(c, NOON, {3: 10, 2: 20, 1: 5, 0: 99})  # the present minute is not over
    rounds(product, NOON, NOON, NOON)
    assert one(product, bank)["rows_written"] == 35
    later = NOON + timedelta(minutes=1)
    product.redis.lake(c, later, {4: 10, 3: 20, 2: 5, 1: 100, 0: 1})
    rounds(product, later)
    assert (one(product, bank)["rows_written"], one(product, bank)["minutes_without_report"]) == (135, 0)
    again = NOON + timedelta(minutes=20)  # the writer started again ten minutes ago
    product.redis.lake(c, again, {10: 7, **{m: 0 for m in range(10)}})
    rounds(product, again)
    assert (one(product, bank)["rows_written"], one(product, bank)["minutes_without_report"]) == (142, 9)


def test_rows_before_counting_began_do_not_count(product):
    bank = customer(product.w, "Bank A")
    c = connection(product.w, bank)
    on(product, NOON - timedelta(minutes=2))
    product.redis.lake(c, NOON, {30: 1000, 2: 4, 1: 5})  # counting began in the middle of the minute with the 4
    rounds(product, NOON)
    assert one(product, bank)["rows_written"] == 5
    product.w.db.execute(text("UPDATE usage_state SET since = :at"), {"at": NOON + timedelta(minutes=30)})  # off and on again
    product.w.db.commit()
    later = NOON + timedelta(minutes=33)
    product.redis.lake(c, later, {10: 1000, 2: 6, 1: 1})
    rounds(product, later)
    assert (one(product, bank)["rows_written"], one(product, bank)["minutes_without_report"]) == (12, 0)


def test_midnight_and_a_pause(product):
    bank = customer(product.w, "Bank A")
    c = connection(product.w, bank)
    night = datetime(2026, 12, 1, 0, 1, 10, tzinfo=timezone.utc)
    on(product, night - timedelta(hours=1))
    product.redis.lake(c, night, {3: 10, 2: 20, 1: 5})
    rounds(product, night)
    assert product.w.all("SELECT day, rows_written FROM usage_rows ORDER BY day") == [(date(2026, 11, 30), 30), (date(2026, 12, 1), 5)]
    product.w.db.execute(text("UPDATE connections SET status = 'paused'"))
    product.w.db.commit()
    resumed = night + timedelta(hours=5)
    rounds(product, night + timedelta(hours=2), resumed)
    product.w.db.execute(text("UPDATE connections SET status = 'active'"))
    product.w.db.commit()
    product.redis.lake(c, resumed + timedelta(minutes=2), {1: 3, 0: 0})
    rounds(product, resumed + timedelta(minutes=2))
    found = one(product, bank, date(2026, 12, 1))
    assert found["rows_written"] == 8 and found["minutes_without_report"] <= 6


def test_other_writers_and_those_that_do_not_count(product):
    bank = customer(product.w, "Bank A")
    counts, silent, young = connection(product.w, bank), connection(product.w, bank), connection(product.w, bank, created=NOON - timedelta(minutes=5))
    on(product)
    product.redis.hashes[f"fusion:usage:{counts}"] = {"2026-11-10": "500", "2026-11-09": "7"}  # the 9th was before counting began
    rounds(product, NOON)
    product.redis.hashes[f"fusion:usage:{counts}"]["2026-11-10"] = "650"
    rounds(product, NOON + timedelta(minutes=1))
    product.redis.hashes[f"fusion:usage:{counts}"]["2026-11-10"] = "3"  # Redis was emptied: what was counted stays
    rounds(product, NOON + timedelta(minutes=2))
    found = one(product, bank)
    assert (found["rows_written"], found["connections"], found["connections_not_counted"]) == (650, 3, 1), (silent, young)


def test_tables_seats_and_modules_are_the_most_of_the_day(product):
    a, b = customer(product.w, "Bank A"), customer(product.w, "Bank B")
    connection(product.w, a, tables=11)  # one of them is switched off
    connection(product.w, a, tables=2, status="paused")
    for name, active in (("usage-1", True), ("usage-2", True), ("usage-3", False)):
        product.w.person(name, a)
        product.w.db.execute(text("UPDATE users SET is_active = :on WHERE username = :n"), {"on": active, "n": name})
    product.w.db.commit()
    product.w.module(bank_id=a)
    connection(product.w, b)
    on(product)
    rounds(product, NOON)
    product.w.db.execute(text("UPDATE users SET is_active = false WHERE username = 'usage-1'"))
    product.w.db.execute(text("DELETE FROM module_settings"))
    product.w.db.commit()
    rounds(product, NOON + timedelta(minutes=1), NOON + timedelta(days=1))
    found = one(product, a)
    assert (found["tables"], found["connections"], found["seats"], found["module_days"], found["days_counted"]) == (10, 1, 2, {"cost": 1}, 2)
    assert (one(product, b)["tables"], one(product, b)["seats"]) == (1, 0)


def test_the_signed_report_and_who_may_read_it(product):
    a, b = customer(product.w, "Bank A"), customer(product.w, "Bank B")
    c = connection(product.w, a)
    connection(product.w, b)
    on(product)
    product.redis.lake(c, NOON, {1: 5})
    rounds(product, NOON)
    with product.w.maker() as db:
        assert usage.close_month(db, datetime(2026, 12, 1, 5, tzinfo=timezone.utc)) == 0  # too early
        assert usage.close_month(db, datetime(2026, 12, 2, 5, tzinfo=timezone.utc)) == 3
        assert usage.close_month(db, datetime(2026, 12, 2, 6, tzinfo=timezone.utc)) == 0
    answer = product.http.get("/usage/reports/2026-11")
    whole = json.loads(answer.content)
    assert "usage-2026-11.json" in answer.headers["content-disposition"] and [x["customer"] for x in whole["customers"]][:2] == ["Bank A", "Bank B"]
    with product.w.maker() as db:
        assert privacy_sign.check(db, whole)["valid"] is True
        whole["customers"][0]["rows_written"] = 1
        assert privacy_sign.check(db, whole)["valid"] is False
    product.w.user = SimpleNamespace(**{**vars(product.w.user), "is_superuser": False, "bank_id": a})
    own = product.http.get("/usage/reports/2026-11").json()
    assert [x["customer"] for x in own["customers"]] == ["Bank A"] and str(b) not in json.dumps(own)
    assert [x["month"] for x in product.http.get("/usage").json()["reports"]] == ["2026-11"]
    assert product.http.put("/usage/counting", json={"on": False}).status_code == 403
    assert product.http.get("/usage/reports/2026-10").status_code == 404
    assert product.http.get("/usage/reports/2026-13").status_code == 422
    product.w.user = SimpleNamespace(**{**vars(product.w.user), "sub_tenant_id": uuid.uuid4()})
    assert product.http.get("/usage").status_code == 403


def test_failures_are_told_without_secrets(product, monkeypatch):
    connection(product.w, customer(product.w, "Bank A"))
    on(product, datetime.now(timezone.utc) - timedelta(hours=1))
    product.redis.away = True
    usage.run_once()
    found = product.w.alerts()
    assert [f.alert_type for f in found] == ["usage_not_counted"] and "secret" not in found[0].message
    product.redis.away = False
    usage.run_once()
    assert product.w.alerts() == []
    monkeypatch.setattr(usage, "close_month", lambda *_: 1 / 0)
    usage.run_once()
    assert [f.alert_type for f in product.w.alerts()] == ["usage_report_missing"]
    assert product.w.all("SELECT counted_at FROM usage_state")[0][0] > datetime.now(timezone.utc) - timedelta(minutes=1)
