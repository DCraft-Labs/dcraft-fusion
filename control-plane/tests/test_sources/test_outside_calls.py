"""Routes that connect to servers outside: who may call them, and how much of the API one person can hold."""
import asyncio
import inspect
import socket
import threading
import time
from types import SimpleNamespace
from uuid import uuid4

import pytest
from fastapi import Depends, FastAPI, HTTPException
from fastapi.testclient import TestClient

from app.api import destination_checks, resource_config, sources
from app.api.platform import connect
from app.auth import outside_calls
from app.utils import db_tester

SOURCES = ["/test-tunnel", "/{id}/test-tunnel", "/{id}/test-connection", "/{id}/discover", "/{id}/discover-schemas", "/{id}/table-schema"]
DESTINATIONS = ["/{id}/test-connection", "/{id}/validate-write-permissions"]


@pytest.mark.parametrize("kind,path", [("sources", p) for p in SOURCES] + [("destinations", p) for p in DESTINATIONS])
def test_reading_is_not_enough(client, make_user, sample_tenant, sample_source, sample_destination, kind, path):
    row = sample_source.source_id if kind == "sources" else sample_destination.destination_id
    body = {"schema_name": "s", "table_name": "t"} if path.endswith("table-schema") else {}
    reader = make_user([f"{kind}:read"], tenant=sample_tenant)
    assert client.post(f"/api/v1/{kind}{path.format(id=row)}", json=body, headers=reader).status_code == 403


def _outside(router, *names):
    return [r for r in router.routes if r.name in names]


def test_no_route_that_waits_for_a_server_holds_the_others():
    waiting = (_outside(sources.router, "test_tunnel_adhoc", "test_source_tunnel", "test_source_connection", "discover_source_schemas", "get_table_schema")
               + _outside(destination_checks.router, "test_destination_connection", "validate_write_permissions")
               + _outside(resource_config.admission_router, "admission_preview", "admission_confirm")
               + _outside(connect.router, "check_settings", "check_destination"))
    assert len(waiting) == 12  # discovery has two addresses
    assert not [r.name for r in waiting if inspect.iscoroutinefunction(r.endpoint)]
    assert not [r.name for r in waiting if outside_calls.one_of_few not in [d.dependency for d in r.dependencies]]


def test_one_person_can_wait_for_a_few_servers_at_once():
    app, held = FastAPI(), threading.Event()
    app.dependency_overrides[outside_calls.get_current_user] = lambda: SimpleNamespace(user_id=who[0])
    who = [uuid4()]

    @app.get("/slow", dependencies=[Depends(outside_calls.one_of_few)])
    def slow():
        held.wait(5)
        return {}

    with TestClient(app) as http:
        got = []
        threads = [threading.Thread(target=lambda: got.append(http.get("/slow").status_code)) for _ in range(outside_calls.EACH)]
        for t in threads:
            t.start()
        until = time.monotonic() + 5
        while sum(outside_calls._running.values()) < outside_calls.EACH and time.monotonic() < until:
            time.sleep(0.01)
        refused = http.get("/slow")
        assert refused.status_code == 429 and "still running" in refused.json()["detail"]
        held.set()
        for t in threads:
            t.join()
        assert got == [200] * outside_calls.EACH
        assert http.get("/slow").status_code == 200, "a finished call gives its place back"
        assert not outside_calls._running


def test_everybody_together_leaves_threads_for_the_rest(monkeypatch):
    monkeypatch.setattr(outside_calls, "ALL", 1)

    async def ask():
        first = outside_calls.one_of_few(SimpleNamespace(user_id=1))
        await first.__anext__()
        with pytest.raises(HTTPException) as refused:
            await outside_calls.one_of_few(SimpleNamespace(user_id=2)).__anext__()
        await first.aclose()
        return refused.value.status_code

    assert asyncio.run(ask()) == 503


@pytest.mark.parametrize("kind", ["mysql", "postgres", "mongodb"])
def test_a_server_that_never_answers_is_given_up(monkeypatch, kind):
    monkeypatch.setattr(db_tester, "SECONDS", 2)
    monkeypatch.setattr("socket.socket.connect", socket.socket.connect)
    with socket.create_server(("127.0.0.1", 0)) as silent:
        begun = time.monotonic()
        extra = {"extra_uri_params": "serverSelectionTimeoutMS=2000&connectTimeoutMS=2000"} if kind == "mongodb" else None
        ok, _, _ = db_tester.test_connection(kind, "127.0.0.1", silent.getsockname()[1], "d", "u", "p", extra_config=extra)
        assert not ok and time.monotonic() - begun < 10
