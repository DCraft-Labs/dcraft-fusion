"""Okta takes a person out of a group, and the person no longer finds the documents of the group, although
the token still names it. Needs beside the variables of conftest.py: SEARCH_BIN and POLICYD_BIN."""
import json
import os
import subprocess

import httpx
import pytest
from sqlalchemy import text

from .conftest import PORTS, SECRET, _port, until
from .okta import Okta

NEEDED = ("SEARCH_BIN", "POLICYD_BIN")
pytestmark = pytest.mark.skipif(not all(os.getenv(n) for n in NEEDED), reason=f"needs {', '.join(NEEDED)}")


@pytest.fixture
def outside():
    """The sign-in service and the embedding server of the search tests."""
    from tests.platform_live.search_parts import Outside

    played = Outside()
    yield played
    played.server.shutdown()


@pytest.fixture
def services(server, outside, tmp_path):
    """The real search service and the real policy service: their addresses and what they wrote."""
    search, policyd, grpc = _port(), _port(), _port()
    common = {"PATH": os.environ["PATH"], "CONTROL_PLANE_URL": f"http://127.0.0.1:{PORTS['api']}", "WORKER_SHARED_SECRET": SECRET, "POLICY_REFRESH": "1s", "ALLOWED_INTERNAL_HOSTS": "127.0.0.1,localhost"}
    log = open(tmp_path / "log", "w")
    running = [subprocess.Popen([os.environ[name]], stdout=log, stderr=log, env={**common, **more}) for name, more in {
        "SEARCH_BIN": {"SEARCH_LISTEN": f"127.0.0.1:{search}", "OIDC_ISSUER": outside.url, "OIDC_AUDIENCE": "search"},
        "POLICYD_BIN": {"LISTEN_ADDR": f"127.0.0.1:{policyd}", "AGENTGATEWAY_ADDR": f"127.0.0.1:{grpc}", "POLICYD_TOKEN": "test-token"}}.items()]
    yield f"http://127.0.0.1:{search}", f"http://127.0.0.1:{policyd}", tmp_path / "log"
    for one in running:
        one.terminate()
        one.wait(20)


def test_the_token_is_older_than_the_truth(world, vendor, outside, connect, services, record_property):
    from app.config import settings
    from app.services.platform import policy_bundle

    search, policyd, log = services
    settings.SEARCH_URL = search
    world.db.execute(text("truncate search_collections cascade"))
    world.db.execute(text("delete from users where email like '%@x.com'"))
    world.db.execute(text("insert into users (username, email, password_hash, is_active) values ('ann', 'ann@x.com', 'x', true), ('bob', 'bob@x.com', 'x', true)"))
    world.db.commit()
    okta = Okta(vendor)
    vendor.routes["/pages"] = lambda r: {"data": [{"id": 1, "title": "Budget", "who": ["group:finance"]}, {"id": 2, "title": "Menu", "who": ["group:everyone"]},
                                                  {"id": 3, "title": "Forgotten"}]}
    pages = world.source("rest", url=vendor.url, auth="none", poll_seconds=30,
                         tables=json.dumps([{"name": "pages", "path": "/pages", "items": "data", "key": "id", "complete": True}]))
    store = world.store(vendor, "title", rights="column", rights_column="who", keep_columns="title", embed_url=outside.url + "/v1", embed_model="first", embed_dimensions=32)
    world.connection(pages, store, "rest", {"pages": ["id"]})
    until(lambda: len(world.rows("select 1 from search.pages")) == 3, lambda: f"the copy ({world.alerts()} {connect.log()[-1500:]})")
    world.call("POST", "/search/collections", {"name": "handbook", "destination_id": store, "dest_schema": "search", "dest_table": "pages", "per_minute": 6000})

    def finds(email, groups=("finance", "everyone"), **more):
        out = httpx.post(search + "/v1/search", json={"collection": "handbook", "question": "plan"}, timeout=30,
                         headers={"Authorization": "Bearer " + outside.token(email, groups=list(groups), **more)})
        assert out.status_code == 200, out.text
        return sorted(h["columns"]["title"] for h in out.json()["hits"])

    def why():
        return f"{world.alerts()} {connect.log()[-800:]} {log.read_text()[-1500:]}"

    def loaded():  # the policy service took over the same rules, with the directory in them
        world.db.rollback()
        out = httpx.post(policyd + "/v1/check/batch", json={"bank_id": None, "questions": []}, headers={"Authorization": "Bearer test-token"}).json()
        return out["etag"] == policy_bundle.build(world.db, None)["etag"]

    until(lambda: finds("ann@x.com") == ["Budget", "Menu"], lambda: "the search with the groups of the token " + why())
    directory = world.source("okta", url=vendor.url, auth="api token", api_token="made-up", poll_seconds=10)
    world.call("PUT", f"/connect/directories/{directory}", {"used": True})
    until(lambda: finds("ann@x.com", groups=()) == ["Budget", "Menu"], lambda: "the search with the groups of the directory " + why())
    until(loaded, lambda: "the load of the directory in the policy service " + why())

    okta.leave("ann", "g1")
    took = until(lambda: finds("ann@x.com") == ["Menu"], lambda: "the end of the membership " + why(), 60)
    record_property("left a group in Okta, seconds until the search refused", round(took, 1))
    assert finds("bob@x.com", groups=()) == ["Budget", "Menu"]
    until(loaded, lambda: "the new groups in the policy service " + why())
    assert "ann@x.com" not in connect.log() + log.read_text()
