"""A real Postgres for the cost tests, because they need its locks, JSON and upserts.

    createdb cost_test && DATABASE_URL=postgresql://…/cost_test alembic upgrade head
    COST_TEST_DATABASE_URL=postgresql://…/cost_test pytest control-plane/tests/unit
"""
import json
import os
import uuid
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, text
from sqlalchemy.orm import sessionmaker

from app.api.platform import cost, cost_bills, cost_more, cost_watch
from app.api.platform.deps import worker_token
from app.auth.dependencies import get_current_user
from app.database import get_db
from app.models.platform import LakeTableStat, ModuleSetting, WarehouseQuery
from app.services.platform import cost_guard, cost_imports, cost_policyd, cost_sources, cost_teams, cost_transfers
from app.services.platform.cost_client import Client

URL = os.environ.get("COST_TEST_DATABASE_URL", "")
needs_db = pytest.mark.skipif(not URL, reason="COST_TEST_DATABASE_URL is not set")
TABLES = ("module_settings, policies, alerts, cost_logins, cost_stops, cost_places, cost_place_hours, "
          "cost_teams, cost_spend, cost_tokens, cost_moves, cost_savings, cost_bills, cost_transfers, warehouse_queries, platform_jobs, query_decisions, lake_table_stats, destinations")


class FakeWarehouse(Client):
    """What the warehouse shows now, set by the test."""

    queries, killed, obeys, error, cancel_error = [], [], True, None, None
    past, shown, by_hour, asked_since = [], [], [], None

    def __init__(self, config, **_):
        self.config, self.notes = config, []

    def __exit__(self, *_):
        pass

    def running(self):
        if FakeWarehouse.error:
            raise FakeWarehouse.error
        return list(FakeWarehouse.queries)

    def cancel(self, query, reason):
        if FakeWarehouse.cancel_error:
            raise FakeWarehouse.cancel_error
        FakeWarehouse.killed.append((query.external_id, reason))
        if FakeWarehouse.obeys:
            FakeWarehouse.queries = [q for q in FakeWarehouse.queries if q.external_id != query.external_id]

    def history(self, since):
        if FakeWarehouse.error:
            raise FakeWarehouse.error
        FakeWarehouse.asked_since = since
        yield list(FakeWarehouse.past)

    def places(self):
        return list(FakeWarehouse.shown)

    def hours(self, since):
        return list(FakeWarehouse.by_hour)


def described(bank_id, engine, queries):
    return [{"shape": "select ?", "fingerprint": "f", "exact": q, "readable": True, "tables": []} for q in queries]


class World:
    def __init__(self, maker):
        self.maker, self.db, self.since = maker, maker(), datetime.now(timezone.utc)
        self.user = SimpleNamespace(user_id=uuid.uuid4(), username="boss", bank_id=None, sub_tenant_id=None, is_superuser=True, roles=["admin"],
                                    permissions=["platform:write"], has_permission=lambda *_: True)
        app = FastAPI()
        app.include_router(cost.router, prefix="/cost")
        app.include_router(cost_watch.router, prefix="/cost")
        app.include_router(cost_more.router, prefix="/cost")
        app.include_router(cost_bills.router, prefix="/cost")
        app.include_router(cost_more.internal_router, prefix="/internal/cost")

        def session():
            with maker() as db:
                yield db

        app.dependency_overrides[get_db] = session
        app.dependency_overrides[worker_token] = lambda: None
        app.dependency_overrides[get_current_user] = lambda: self.user
        self.http = TestClient(app)

    def module(self, engines=None, bank_id=None):
        self.db.add(ModuleSetting(module="cost", enabled=True, options={"engines": engines or {}}, bank_id=bank_id))
        self.db.commit()

    def login(self, engine="snowflake", bank_id=None, **config):
        key = uuid.uuid4()
        self.db.execute(text("""INSERT INTO destinations (destination_id, destination_name, connector_definition_id, connector_version,
            connection_config, bank_id) SELECT :id, :name, connector_id, '1', cast(:config as jsonb), :bank FROM connector_definitions
            WHERE connector_type = :engine LIMIT 1"""), {"id": key, "name": f"{engine} login", "engine": engine, "bank": bank_id,
                                                        "config": json.dumps(config)})
        self.db.commit()
        return key

    def person(self, name, bank_id=None):
        """The caller as the gateways name them."""
        found = self.all("""INSERT INTO users (username, email, password_hash, bank_id) VALUES (:n, :n || '@example.com', 'x', :b)
            ON CONFLICT (username) DO UPDATE SET bank_id = excluded.bank_id RETURNING user_id""", n=name, b=bank_id)
        self.db.commit()
        return f"user:{found[0][0]}"

    def ran(self, usd, days_ago=0, subject="ana", engine="snowflake", **more):
        values = {"external_id": uuid.uuid4().hex, "started_at": datetime.now(timezone.utc) - timedelta(days=days_ago),
                  "sql_shape": "select a from lake.t", "fingerprint": "f", "readable": True, "failed": False, "tables": [], "waste": [], **more}
        self.db.add(WarehouseQuery(cost_usd=usd, subject=subject, engine=engine, **values))
        self.db.commit()

    def all(self, sql, **values):
        self.db.rollback()
        return self.db.execute(text(sql), values).all()

    def evidence(self):
        """Entries since the test began. The ledger cannot be emptied."""
        return self.all("SELECT kind, body FROM evidence WHERE at >= :since ORDER BY seq", since=self.since)

    def alerts(self, open_only=True):
        return self.all("SELECT alert_type, severity, title, message FROM alerts" + (" WHERE NOT resolved" if open_only else "")
                        + " ORDER BY triggered_at")


@pytest.fixture
def world(monkeypatch):
    if not URL.rsplit("/", 1)[-1].split("?")[0].endswith("_test"):
        pytest.exit("COST_TEST_DATABASE_URL must name a database that ends with _test: the tests empty it")
    engine = create_engine(URL)
    maker = sessionmaker(bind=engine, autoflush=False)
    with engine.begin() as c:
        c.execute(text(f"TRUNCATE {TABLES} CASCADE"))
        for kind in cost_sources.ENGINES:
            if not c.execute(text("SELECT 1 FROM connector_definitions WHERE connector_type = :t"), {"t": kind}).first():
                c.execute(text("""INSERT INTO connector_definitions (connector_name, connector_type, category, latest_version)
                    VALUES (:t, :t, 'destination', '1')"""), {"t": kind})
    for module in (cost_guard, cost_imports, cost_teams, cost_transfers, cost_watch):
        monkeypatch.setattr(module, "SessionLocal", maker)
    monkeypatch.setattr(cost_sources, "CLIENTS", {e: FakeWarehouse for e in cost_sources.ENGINES})
    monkeypatch.setattr(cost_policyd, "analyze", described)
    for name, value in (("queries", []), ("killed", []), ("obeys", True), ("error", None), ("cancel_error", None), ("past", []),
                        ("shown", []), ("by_hour", []), ("asked_since", None)):
        monkeypatch.setattr(FakeWarehouse, name, value)
    made = World(maker)
    yield made
    made.db.close()
    engine.dispose()


__all__ = ["FakeWarehouse", "LakeTableStat", "needs_db", "world"]
