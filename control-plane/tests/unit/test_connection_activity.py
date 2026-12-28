"""``/connections/{id}/activity``, ``/events`` and the sink fields of ``/stats``: in-memory SQLite and a fake Redis."""
import json
import uuid
from datetime import datetime, timedelta
from types import SimpleNamespace

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient
from sqlalchemy import create_engine
from sqlalchemy.orm import sessionmaker
from sqlalchemy.pool import StaticPool

from app.api import connection_activity, connections
from app.auth.dependencies import get_current_user
from app.database import Base, get_db
from app.models.auth import AuditLog
from app.models.connection import Connection, Stream
from app.models.connector import ConnectorDefinition
from app.models.monitoring import ConnectionRun, InitialLoadCheckpoint
from app.models.schema_evolution import SchemaChangeEvent
from app.models.source_destination import Destination, Source
from app.models.system import Alert
from app.services.keys.models import CustomerDataKey

TENANT, BANK = uuid.uuid4(), uuid.uuid4()
T0 = datetime(2026, 1, 1, 12, 0, 0)


class FakeRedis:
    def __init__(self):
        self.values, self.down = {}, False

    def get(self, key):
        if self.down:
            raise ConnectionError("redis down")
        return self.values.get(key)

    def xlen(self, key):
        return 0


@pytest.fixture
def env(monkeypatch):
    import redis

    fake = FakeRedis()
    monkeypatch.setattr(redis, "from_url", lambda *a, **k: fake)
    engine = create_engine("sqlite://", connect_args={"check_same_thread": False}, poolclass=StaticPool)
    models = (ConnectorDefinition, Source, Destination, Connection, Stream, Alert, SchemaChangeEvent, AuditLog,
              ConnectionRun, InitialLoadCheckpoint, CustomerDataKey)
    Base.metadata.create_all(engine, tables=[m.__table__ for m in models])
    db = sessionmaker(bind=engine)()

    kind = ConnectorDefinition(connector_name="x", connector_type="mongodb", category="source", latest_version="1")
    db.add(kind)
    db.flush()
    definition = kind.connector_id
    source = Source(source_name="s", connector_definition_id=definition, connector_version="1", host="h", port=1,
                    database_name="shop", username="u", password_encrypted="p", bank_id=BANK, sub_tenant_id=TENANT)
    dest = Destination(destination_name="d", connector_definition_id=definition, connector_version="1",
                       connection_config={"namespace": "lake"}, bank_id=BANK, sub_tenant_id=TENANT)
    db.add_all([source, dest])
    db.flush()
    conn = Connection(connection_name="c", source_id=source.source_id, destination_id=dest.destination_id,
                      sync_mode="cdc", sync_type="REALTIME", status="active", bank_id=BANK, sub_tenant_id=TENANT, created_at=T0)
    db.add(conn)
    db.flush()
    stream = Stream(connection_id=conn.connection_id, stream_name="orders", sync_mode="cdc", source_schema_name="shop",
                    source_table_name="orders_v1", destination_table_name="orders")
    db.add(stream)
    db.commit()

    app = FastAPI()
    app.include_router(connections.router, prefix="/api/v1/connections")
    app.include_router(connection_activity.router, prefix="/api/v1/connections")
    app.dependency_overrides[get_db] = lambda: db
    user = SimpleNamespace(user_id=uuid.uuid4(), bank_id=BANK, sub_tenant_id=TENANT, username="t")
    app.dependency_overrides[get_current_user] = lambda: user
    cid = conn.connection_id
    yield SimpleNamespace(app=app, client=TestClient(app), db=db, redis=fake, user=user, conn=conn,
                          stream=stream, source=source, base=f"/api/v1/connections/{cid}")
    db.close()


def test_same_auth_and_tenant_scoping(env):
    env.user.sub_tenant_id = uuid.uuid4()
    for path in ("activity", "events", "stats"):
        assert env.client.get(f"{env.base}/{path}").status_code == 404
    del env.app.dependency_overrides[get_current_user]
    for path in ("activity", "events"):
        assert env.client.get(f"{env.base}/{path}").status_code in (401, 403)


def test_activity_never_reported(env):
    assert env.client.get(f"{env.base}/activity").json() == {
        "available": False, "updated_at": None, "minutes": [], "tables": [], "commits": []}


def test_activity_redis_down_is_an_error_not_empty(env):
    env.redis.down = True
    assert env.client.get(f"{env.base}/activity").status_code == 503


def test_activity_maps_destination_to_source_table(env):
    ops = {"inserts": 2, "updates": 1, "deletes": 0}

    def table(dest, name):
        return {"table": name, "destination_table": dest, "last_commit_at": "2026-01-01T12:00:00Z",
                "inserts_1h": 2, "updates_1h": 1, "deletes_1h": 0}

    env.redis.values[f"fusion:sink:activity:{env.conn.connection_id}"] = json.dumps({
        "updated_at": "2026-01-01T12:00:05Z",
        "minutes": [{"t": "2026-01-01T12:00:00Z", **ops}],
        "tables": [table("lake.orders", "shop.orders"), table("lake.other", "shop.other")],
        "commits": [{"seq": 1, "at": "2026-01-01T12:00:00.000Z", "duration_ms": 9, **ops,
                     "tables": [{"table": "shop.orders", "destination_table": "lake.orders", "rows": 3}]}],
    })
    body = env.client.get(f"{env.base}/activity").json()
    assert body["available"] is True and body["updated_at"] == "2026-01-01T12:00:05Z"
    assert body["minutes"] == [{"t": "2026-01-01T12:00:00Z", **ops}]
    # the renamed stream is resolved; a table with no stream keeps what the sink reported
    assert [t["table"] for t in body["tables"]] == ["shop.orders_v1", "shop.other"]
    assert body["commits"][0]["tables"] == [{"table": "shop.orders_v1", "rows": 3}]


def test_events_empty_has_only_what_exists(env):
    events = env.client.get(f"{env.base}/events").json()
    assert [(e["kind"], e["message"]) for e in events] == [("connection", "Connection created")]


def test_events_merged_newest_first(env):
    db, cid = env.db, env.conn.connection_id
    at = lambda m: T0 + timedelta(minutes=m)

    def change(source_id, table, m, **kw):
        return SchemaChangeEvent(source_id=source_id, table_name=table, change_type="column_added", new_schema={},
                                 schema_diff={}, detected_at=at(m), detected_by="t", is_breaking=False,
                                 status="pending", **kw)

    db.add_all([
        change(env.source.source_id, "orders_v1", 1),
        change(env.source.source_id, "not_synced", 2),      # other table of the source: not this connection's
        change(env.source.source_id, "orders_v1", -5),      # before the connection existed
        change(cid, "anything", 3),
        Alert(connection_id=cid, alert_type="lag", severity="critical", title="Lag", message="too high",
              triggered_at=at(4)),
        InitialLoadCheckpoint(connection_id=cid, stream_id=env.stream.stream_id, source_table="orders_v1",
                              status="failed", error="boom", started_at=at(5), last_updated_at=at(6)),
        AuditLog(action="connection.update", resource_type="connection", resource_id=cid, status="success",
                 details={}, created_at=at(7)),
    ])
    db.commit()
    env.redis.values[f"fusion:sink:stats:{cid}"] = json.dumps(
        {"last_error": "commit: 409", "last_error_at": "2026-01-01T12:08:00Z"})

    events = env.client.get(f"{env.base}/events").json()
    assert [(e["kind"], e["severity"], e["message"]) for e in events] == [
        ("sink_error", "error", "commit: 409"),
        ("connection", "info", "Connection settings updated"),
        ("initial_load", "error", "Initial load failed for orders_v1: boom"),
        ("initial_load", "info", "Initial load started"),
        ("alert", "error", "Lag: too high"),
        ("schema_change", "info", "Column added on anything (pending)"),
        ("schema_change", "info", "Column added on orders_v1 (pending)"),
        ("connection", "info", "Connection created"),
    ]
    assert events[0]["at"] == "2026-01-01T12:08:00+00:00"
    assert len(env.client.get(f"{env.base}/events?limit=2").json()) == 2
    assert env.client.get(f"{env.base}/events?limit=0").status_code == 422


def test_events_skip_undated_sink_error_and_survive_redis_down(env):
    env.redis.values[f"fusion:sink:stats:{env.conn.connection_id}"] = json.dumps({"last_error": "old sink"})
    assert [e["kind"] for e in env.client.get(f"{env.base}/events").json()] == ["connection"]
    env.redis.down = True
    assert env.client.get(f"{env.base}/events").status_code == 200


SINK_FIELDS = ("sink_errors", "sink_last_error", "commits", "last_commit_at")


def test_stats_reports_sink_fields(env):
    env.redis.values[f"fusion:sink:stats:{env.conn.connection_id}"] = json.dumps(
        {"events_applied": 5, "commits": 3, "errors": 0, "last_commit_at": "2026-01-01T12:00:00Z"})
    body = env.client.get(f"{env.base}/stats").json()
    assert [body[k] for k in SINK_FIELDS] == [0, None, 3, "2026-01-01T12:00:00Z"]
    assert body["lag_events"] == 0


def test_stats_without_a_sink_is_null_not_zero(env, monkeypatch):
    monkeypatch.setattr(connections, "_compute_cdc_live_stats",
                        lambda _id: {"events_per_hour": 0, "lag_seconds": None})
    body = env.client.get(f"{env.base}/stats").json()
    assert [body[k] for k in SINK_FIELDS] == [None, None, None, None]
    assert body["lag_events"] is None
