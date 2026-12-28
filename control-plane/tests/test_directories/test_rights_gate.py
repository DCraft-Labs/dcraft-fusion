"""Rows of a REST API or a webhook are not readable for everybody because of one setting far away."""
import pytest

from app.models.connection import Connection
from app.services.platform import connect_settings


SEARCH = {"url": "https://q.example.com", "text_columns": "title", "embed_url": "https://e.example.com", "embed_model": "m",
          "embed_dimensions": 8, "rights": "access"}


@pytest.fixture
def pair(make_connector, make_source, make_destination, bank):
    source = make_source(make_connector("source", "rest"), source_name="Tickets", bank_id=bank, config={"connect": {"url": "https://api.example.com", "tables": "[]", "auth": "none"}})
    destination = make_destination(make_connector("destination", "qdrant"), destination_name="Search", status="active", bank_id=bank,
                                   connection_config={"connect": SEARCH})
    return source, destination


@pytest.fixture
def running(db_session, pair, sample_tenant):
    source, destination = pair
    row = Connection(connection_name="c", source_id=source.source_id, destination_id=destination.destination_id, status="active",
                     sync_mode="cdc", sync_type="REALTIME", bank_id=source.bank_id, sub_tenant_id=sample_tenant)
    db_session.add(row)
    db_session.commit()
    return row


def change(client, headers, kind, row_id, **settings):
    return client.patch(f"/api/v1/connect/{kind}/{row_id}", json={"settings": settings}, headers=headers)


def test_opening_the_destination_needs_the_owner_of_the_source(client, worker, db_session, pair, running, admin_headers):
    source, destination = pair
    out = change(client, admin_headers, "destinations", destination.destination_id, rights="everyone")
    assert out.status_code == 409 and "Tickets does not say who may read" in out.json()["detail"], out.text
    out = change(client, admin_headers, "sources", source.source_id, everyone_may_read=True)
    assert out.status_code == 200, out.text
    out = change(client, admin_headers, "destinations", destination.destination_id, rights="everyone")
    assert out.status_code == 200, out.text
    assert worker("GET", f"/connect/destinations/{running.connection_id}").json()["settings"]["rights"] == "everyone"
    out = change(client, admin_headers, "sources", source.source_id, everyone_may_read=False)
    assert out.status_code == 409


def test_a_connection_from_before_is_not_written(client, worker, db_session, pair, running, admin_headers):
    _, destination = pair
    destination.connection_config = {"connect": {**connect_settings.of(destination.connection_config), "rights": "everyone"}}
    db_session.commit()
    out = worker("GET", f"/connect/destinations/{running.connection_id}")
    assert out.status_code == 409 and "Everybody may read these rows" in out.json()["detail"]
    running.status = "draft"
    db_session.commit()
    out = client.post(f"/api/v1/connections/{running.connection_id}/activate", json={"validate_first": False}, headers=admin_headers)
    assert out.status_code == 409 and "Tickets" in out.json()["detail"], out.text


def test_other_settings_and_sources_are_left_alone(client, db_session, pair, running, admin_headers, make_connector, make_source):
    source, destination = pair
    assert change(client, admin_headers, "destinations", destination.destination_id, rights="column", rights_column="may_read").status_code == 200
    running.source_id = make_source(make_connector("source", "google_drive"), source_name="Drive", config={"connect": {}}).source_id
    db_session.commit()
    assert change(client, admin_headers, "destinations", destination.destination_id, rights="everyone").status_code == 200
