"""The address of a webhook belongs to one source, and nobody can take it."""
import re
from datetime import datetime, timezone

import pytest

NAME = "orders"


@pytest.fixture
def hooks(client, admin_headers, make_connector):
    make_connector("source", "webhook")

    def make(name, **more):
        out = client.post("/api/v1/connect/sources", headers=admin_headers, json={"name": name, "connector_type": "webhook", "settings": {
            "endpoint": NAME, "scheme": "github", "secret": "made-up-secret-0123", "everyone_may_read": True, **more}})
        assert out.status_code == 201, out.text
        return out.json()["id"]
    return make


@pytest.fixture
def older(make_connector, make_source, bank):
    """A source as the versions before stored it."""
    def make(name, **fields):
        return make_source(make_connector("source", "webhook"), source_name=name, bank_id=bank, **fields,
                           config={"connect": {"endpoint": NAME, "scheme": "github", "max_kb": 1024}})
    return make


@pytest.fixture
def read(worker):
    return lambda: {s["source_id"]: s["settings"] for s in worker("GET", "/connect/sources").json()}


def shown(client, headers, source_id):
    return client.get(f"/api/v1/connect/sources/{source_id}/address", headers=headers).json()


def test_a_new_source_cannot_take_an_address(client, admin_headers, hooks, older, read):
    old = str(older("From before").source_id)
    new, own = hooks("Same name", own_address=False), hooks("Same name again")
    given = read()
    assert given[old]["short_address"] is True
    assert given[new]["short_address"] is False and given[own]["short_address"] is False
    assert len({given[i]["address"] for i in (old, new, own)}) == 3
    assert all(re.fullmatch("[0-9a-f]{32}", s["address"]) and s["customer"] for s in given.values())
    assert not any("own_address" in s for s in given.values())
    assert shown(client, admin_headers, new) == {"path": f"/hooks/{given[new]['address']}/{NAME}", "old_path": None}
    assert shown(client, admin_headers, old) == {"path": f"/hooks/{given[old]['address']}/{NAME}", "old_path": f"/hooks/{NAME}"}
    assert old not in str(shown(client, admin_headers, old))


def test_an_old_source_keeps_its_address_until_its_name_changes(client, admin_headers, older, read):
    second = str(older("Second", created_at=datetime(2026, 2, 1, tzinfo=timezone.utc)).source_id)
    first = str(older("First", created_at=datetime(2026, 1, 1, tzinfo=timezone.utc)).source_id)
    assert [read()[i]["short_address"] for i in (first, second)] == [True, False]

    def change(**settings):
        out = client.patch(f"/api/v1/connect/sources/{first}", headers=admin_headers, json={"settings": {
            "secret": "made-up-secret-0123", "everyone_may_read": True, **settings}})
        assert out.status_code == 200, out.text
    before = read()[first]["address"]
    change(max_kb=2048)
    assert read()[first]["short_address"] is True
    change(endpoint="another")
    change(endpoint=NAME)  # given up is given up
    assert read()[first]["short_address"] is False and read()[first]["address"] == before


def test_files_are_read_with_the_share_of_their_customer(make_connector, make_source, bank, read):
    made = make_source(make_connector("source", "files_s3"), source_name="Files", bank_id=bank, config={"connect": {"tables": "a = *.csv"}})
    other = make_source(make_connector("source", "rest"), source_name="Other", bank_id=bank, config={"connect": {"url": "https://x.example"}})
    given = read()
    assert given[str(made.source_id)]["customer"] == str(bank) and "customer" not in given[str(other.source_id)]
