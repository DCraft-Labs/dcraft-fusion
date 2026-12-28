"""Everybody but a superuser sees only what of the running system serves connections of their own customer."""
import hashlib
import json
from datetime import datetime, timezone
from uuid import uuid4

from app.api import monitoring
from app.models.monitoring import WorkerHeartbeat

from ..api_fixtures import *  # noqa: F401,F403
from ..test_connections.conftest import make_connection, sample_connection  # noqa: F401

import pytest


@pytest.fixture
def others(db_session, sample_source, sample_destination):
    """A connection of another customer."""
    from app.models.connection import Connection
    row = Connection(connection_name="Theirs", source_id=sample_source.source_id, destination_id=sample_destination.destination_id,
                     sync_mode="cdc", sync_type="CDC", status="active", sub_tenant_id=uuid4())
    db_session.add(row)
    db_session.commit()
    return row


def beat(db, worker_id, connection_id=None):
    db.add(WorkerHeartbeat(worker_id=worker_id, worker_type="cdc-worker", connection_id=connection_id, status="running", hostname="node-7",
                           pod_name=f"{worker_id}-pod", last_error="could not read theirs.orders", events_processed=5,
                           last_heartbeat_at=datetime.now(timezone.utc)))
    db.commit()


def test_workers(client, db_session, sample_connection, others, admin_headers, stranger_headers, superuser_headers):
    beat(db_session, "mine", sample_connection.connection_id)
    beat(db_session, "theirs", others.connection_id)
    beat(db_session, "everybodys")
    seen = client.get("/api/v1/monitoring/workers", headers=admin_headers).json()["workers"]
    assert sorted(w["worker_id"] for w in seen) == ["Shared worker", "mine"]
    shared = next(w for w in seen if w["worker_id"] == "Shared worker")
    assert (shared["hostname"], shared["pod_name"], shared["last_error"], shared["events_processed"]) == (None, None, None, 0)
    assert client.get("/api/v1/monitoring/workers", headers=stranger_headers).json()["workers"] == []
    assert len(client.get("/api/v1/monitoring/workers", headers=superuser_headers).json()["workers"]) == 3


def test_pods(client, monkeypatch, sample_connection, others, admin_headers, stranger_headers, superuser_headers):
    def committer(connection):
        return f"fusion-committer-{hashlib.sha256(str(connection.connection_id).encode()).hexdigest()[:10]}-7d9f-abcde"

    names = [committer(sample_connection), committer(others), "fusion-control-plane-0"]
    monkeypatch.setattr(monitoring, "_k8s_get", lambda path: {"items": [{"metadata": {"name": n}} for n in names]})

    def seen(headers):
        return [p["name"] for p in client.get("/api/v1/monitoring/pods", headers=headers).json()["pods"]]

    assert seen(admin_headers) == [names[0]]
    assert seen(stranger_headers) == []
    assert seen(superuser_headers) == names


def test_figures_of_health(client, fake_redis, sample_connection, others, admin_headers, stranger_headers, superuser_headers):
    for connection, letters in ((sample_connection, 1), (others, 2)):
        for _ in range(letters):
            fake_redis.lpush("fusion:transforms:dead-letter", json.dumps({"connection_id": str(connection.connection_id), "task_id": str(uuid4())}))
        fake_redis.set(f"fusion:sink:stats:{connection.connection_id}", json.dumps({"events_applied": 10 * letters}))

    def figures(headers=None):
        body = client.get("/api/v1/monitoring/health", headers=headers or {}).json()
        return body["services"]["dead_letter"], (body["sink_metrics"] or {}).get("events_applied")

    assert figures(admin_headers) == (1, 10)
    assert figures(stranger_headers) == (0, 0)
    assert figures(superuser_headers) == (3, 30)
    assert client.get("/api/v1/monitoring/health").json().keys() == {"status"}  # the probes of Kubernetes sign in as nobody
