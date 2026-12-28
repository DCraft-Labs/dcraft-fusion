"""What this worker must not read, and names that must stay names."""
import sys
import types
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
sys.modules.setdefault("redis", types.ModuleType("redis"))

from connectors.tls import NO_TLS, needs_tls  # noqa: E402


def test_a_source_that_needs_tls():
    assert needs_tls(True, {}) and needs_tls(True, None) and needs_tls(True, {"ssl_mode": "verify_full"}) and needs_tls(True, {"ssl_mode": "strict"})
    assert not needs_tls(False, {"ssl_mode": "require"}) and not needs_tls(True, {"ssl_mode": "prefer"}) and "CAPTURE_FIRST_LOAD" in NO_TLS


@pytest.mark.parametrize("schema,table,path", [("public", "orders", "public/orders"), ("a b", "x?y#z", "a%20b/x%3Fy%23z"),
                                               ("a", "../../other/public/orders", "_/_"), ("..", "x", "_/_"), ("a", "..", "_/_")])
def test_a_table_name_never_leads_to_another_source(monkeypatch, schema, table, path):
    httpx = pytest.importorskip("httpx")
    bridge = pytest.importorskip("cdc_worker.transform_bridge")
    asked = []

    class Client:
        def __init__(self, **_):
            pass

        def __enter__(self):
            return self

        def __exit__(self, *_):
            pass

        def get(self, url, headers, params):
            asked.append(str(httpx.URL(url)))
            assert (params == {"schema": schema, "table": table}) == (path == "_/_")
            return types.SimpleNamespace(status_code=404)

    monkeypatch.setattr(httpx, "Client", Client)
    made = types.SimpleNamespace(_base="http://cp", _worker_id="w", _headers={})
    assert bridge.TransformBridge._fetch_routes(made, "mine", schema, table) == []
    assert asked == [f"http://cp/api/v1/internal/workers/w/transform-route/mine/{path}"]


def test_a_refusal_is_not_an_outage(monkeypatch):
    """Routes read earlier are for a control plane that is away. When it says no, a table may have to be encrypted or cut now."""
    httpx = pytest.importorskip("httpx")
    module = pytest.importorskip("cdc_worker.transform_bridge")
    now, answers = [1000.0], []

    def answer(request):
        said = answers.pop(0)
        if said is None:
            raise httpx.ConnectError("away", request=request)
        return httpx.Response(said, json=[{"connection_id": "c"}] if said == 200 else {"detail": "Set CDC_EVENT_FORMAT=2 on the workers."})

    real = httpx.Client
    monkeypatch.setattr(httpx, "Client", lambda **kw: real(transport=httpx.MockTransport(answer)))
    monkeypatch.setattr(module.time, "time", lambda: now[0])
    bridge = module.TransformBridge("http://cp", "t", "w", redis_client=None)

    def ask(*said):
        answers[:] = said
        now[0] += 3600
        return bridge._resolve_routes("s", "public", "people")

    routes = ask(200)
    assert routes and ask(503) == routes and ask(None) == routes, "an outage"
    with pytest.raises(module.RouteLookupError, match="CDC_EVENT_FORMAT=2"):
        ask(409)
    for said in (409, 503, None):  # the old routes do not come back
        with pytest.raises(module.RouteLookupError):
            ask(said)
    assert ask(200) == routes
