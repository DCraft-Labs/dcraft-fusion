"""Connections API against PostgreSQL: create, read, change and delete.

Starting, pausing, figures and streams are in test_api_actions.py.
"""
import json
from uuid import uuid4

import pytest

from app.config import settings
from app.models.auth import AuditLog
from app.models.capture import CaptureSlot
from app.models.connection import Connection, Stream

URL = "/api/v1/connections"


@pytest.fixture
def new_connection(sample_source, sample_destination):
    return {
        "connection_name": "New Connection",
        "source_id": str(sample_source.source_id),
        "destination_id": str(sample_destination.destination_id),
    }


ORDERS = {
    "stream_name": "orders", "source_schema_name": "shop", "source_table_name": "orders",
    "destination_table_name": "orders", "primary_keys": ["order_id"],
}


class TestListConnections:
    def test_list(self, client, admin_headers, sample_connection):
        response = client.get(URL, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["total"] == 1
        connection = data["connections"][0]
        assert connection["connection_id"] == str(sample_connection.connection_id)
        assert connection["source"]["connector_type"] == "mysql"
        assert connection["destination"]["connector_type"] == "postgresql"

    def test_filters(self, client, admin_headers, make_connection, sample_source):
        make_connection("active")
        make_connection("paused")

        def found(**query):
            data = client.get(URL, params=query, headers=admin_headers).json()
            assert data["total"] == len(data["connections"])
            return sorted(c["status"] for c in data["connections"])

        assert found(status="active") == ["active"]
        assert found(source_id=str(sample_source.source_id)) == ["active", "paused"]
        assert found(source_id=str(uuid4())) == []
        assert found(destination_id=str(uuid4())) == []
        assert found(search="(PAUSED)") == ["paused"]

    def test_pagination(self, client, admin_headers, make_connection):
        for status in ("active", "paused", "draft"):
            make_connection(status)
        data = client.get(URL, params={"page": 2, "page_size": 2}, headers=admin_headers).json()

        assert (data["page"], data["page_size"], data["total"], data["total_pages"]) == (2, 2, 3, 2)
        assert len(data["connections"]) == 1

    def test_other_tenants_see_nothing(self, client, stranger_headers, sample_connection):
        assert client.get(URL, headers=stranger_headers).json()["total"] == 0


class TestCreateConnection:
    def test_create_draft(self, client, admin_headers, new_connection, sample_tenant, db_session, fake_redis):
        response = client.post(URL, json=new_connection, headers=admin_headers)

        assert response.status_code == 201
        data = response.json()
        assert data["connection_name"] == "New Connection"
        assert (data["sync_mode"], data["status"]) == ("cdc", "draft")
        assert data["sub_tenant_id"] == str(sample_tenant)
        assert db_session.query(AuditLog).filter_by(
            action="connection.create", resource_id=data["connection_id"]).count() == 1
        assert fake_redis.published == []

    def test_create_active_starts_streaming(self, client, admin_headers, new_connection, db_session, fake_redis):
        response = client.post(URL, json={**new_connection, "status": "active"}, headers=admin_headers)

        assert response.status_code == 201
        connection_id = response.json()["connection_id"]
        [(channel, message)] = fake_redis.published
        assert channel == "fusion:commands"
        assert json.loads(message)["action"] == "start-streaming"
        assert json.loads(message)["connection_id"] == connection_id
        stored = db_session.query(Connection).filter_by(connection_id=connection_id).one()
        assert stored.initial_load_started_at is not None

    def test_create_with_streams(self, client, admin_headers, new_connection, db_session):
        response = client.post(URL, json={**new_connection, "streams": [ORDERS]}, headers=admin_headers)

        assert response.status_code == 201
        # There can be thousands, so the answer leaves them out.
        assert response.json()["streams"] is None
        stream = db_session.query(Stream).filter_by(connection_id=response.json()["connection_id"]).one()
        assert (stream.source_table_name, stream.primary_keys, stream.is_enabled) == ("orders", ["order_id"], True)
        assert stream.destination_schema_name == "public"  # from the destination

    @pytest.mark.parametrize("lost", [{"selected_columns": ["order_id", "total"]}, {"column_mapping": {"total": "sum"}}])
    def test_choice_of_columns_is_refused(self, client, admin_headers, new_connection, lost):
        """No worker applies it, so every column would be copied."""
        body = {**new_connection, "streams": [{**ORDERS, **lost}]}
        assert client.post(URL, json=body, headers=admin_headers).status_code == 422

    def test_duplicate_name(self, client, admin_headers, new_connection, sample_connection):
        body = {**new_connection, "connection_name": sample_connection.connection_name}
        response = client.post(URL, json=body, headers=admin_headers)

        assert response.status_code == 400
        assert "already exists" in response.json()["detail"]

    @pytest.mark.parametrize("field, name", [("source_id", "Source"), ("destination_id", "Destination")])
    def test_unknown_endpoint(self, client, admin_headers, new_connection, field, name):
        missing = str(uuid4())
        response = client.post(URL, json={**new_connection, field: missing}, headers=admin_headers)

        assert response.status_code == 404
        assert response.json()["detail"] == f"{name} {missing} not found"

    def test_endpoints_of_another_tenant(self, client, stranger_headers, new_connection):
        assert client.post(URL, json=new_connection, headers=stranger_headers).status_code == 404

    def test_active_connection_must_be_valid(self, client, admin_headers, new_connection, make_source, make_connector):
        source = make_source(make_connector("source", "mysql", supports_cdc=False), source_name="No CDC")
        body = {**new_connection, "source_id": str(source.source_id), "status": "active"}
        response = client.post(URL, json=body, headers=admin_headers)

        assert response.status_code == 400
        assert "does not support CDC" in response.json()["detail"]

    def test_scheduled_syncs_are_gone(self, client, admin_headers, new_connection):
        for old in ({"sync_mode": "full_refresh"}, {"sync_type": "SCHEDULED"}):
            assert client.post(URL, json={**new_connection, **old}, headers=admin_headers).status_code == 422

    def test_connect_service_needs_the_capture_worker(
        self, client, admin_headers, new_connection, make_destination, make_connector, monkeypatch
    ):
        clickhouse = make_destination(make_connector("destination", "clickhouse"), destination_name="Events",
                                      connection_config={"connect": {"host": "clickhouse.example.com"}})
        body = {**new_connection, "destination_id": str(clickhouse.destination_id)}

        refused = client.post(URL, json=body, headers=admin_headers)
        assert refused.status_code == 409
        assert "CAPTURE_FIRST_LOAD" in refused.json()["detail"]

        monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mysql")
        assert client.post(URL, json=body, headers=admin_headers).status_code == 201

    def test_superuser_without_a_tenant(self, client, superuser_headers, new_connection):
        assert client.post(URL, json=new_connection, headers=superuser_headers).status_code == 201

    def test_requires_permission(self, client, user_headers, new_connection):
        assert client.post(URL, json=new_connection, headers=user_headers).status_code == 403


class TestGetConnection:
    def test_get(self, client, user_headers, sample_connection, sample_stream):
        response = client.get(f"{URL}/{sample_connection.connection_id}", headers=user_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["connection_id"] == str(sample_connection.connection_id)
        assert data["connection_name"] == sample_connection.connection_name
        assert data["source"]["source_name"] == "Orders MySQL"
        assert data["destination"]["destination_name"] == "Reporting PostgreSQL"
        assert data["streams"] is None  # they have their own address, with pages

    def test_not_found(self, client, admin_headers):
        assert client.get(f"{URL}/{uuid4()}", headers=admin_headers).status_code == 404

    def test_other_tenant(self, client, stranger_headers, sample_connection):
        assert client.get(f"{URL}/{sample_connection.connection_id}", headers=stranger_headers).status_code == 404

    def test_requires_auth(self, client, sample_connection):
        url = f"{URL}/{sample_connection.connection_id}"

        assert client.get(url).status_code == 403  # FastAPI's answer when the header is missing
        assert client.get(url, headers={"Authorization": "Bearer wrong"}).status_code == 401


class TestUpdateConnection:
    def test_update(self, client, admin_headers, sample_connection):
        body = {"connection_name": "Renamed", "resource_limits": {"parallelism": 2}}
        response = client.patch(f"{URL}/{sample_connection.connection_id}", json=body, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["connection_name"], data["resource_limits"]) == ("Renamed", {"parallelism": 2})
        assert data["status"] == "active"

    def test_name_of_another_connection(self, client, admin_headers, sample_connection, make_connection):
        other = make_connection("draft")
        response = client.patch(f"{URL}/{sample_connection.connection_id}",
                                json={"connection_name": other.connection_name}, headers=admin_headers)

        assert response.status_code == 400

    def test_unknown_settings_are_refused(self, client, admin_headers, sample_connection):
        response = client.patch(f"{URL}/{sample_connection.connection_id}", json={"sync_enabled": False}, headers=admin_headers)

        assert response.status_code == 422

    def test_not_found(self, client, admin_headers):
        assert client.patch(f"{URL}/{uuid4()}", json={"connection_name": "X"}, headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, sample_connection):
        response = client.patch(f"{URL}/{sample_connection.connection_id}", json={"connection_name": "X"}, headers=user_headers)

        assert response.status_code == 403


class TestDeleteConnection:
    def test_delete_draft(self, client, admin_headers, make_connection, new_connection, db_session, fake_redis):
        connection = make_connection("draft")
        name, url = connection.connection_name, f"{URL}/{connection.connection_id}"

        assert client.delete(url, headers=admin_headers).status_code == 204

        assert client.get(url, headers=admin_headers).status_code == 404
        db_session.refresh(connection)
        assert connection.is_deleted
        assert fake_redis.published == []  # it never ran
        # The name can be used again.
        assert client.post(URL, json={**new_connection, "connection_name": name}, headers=admin_headers).status_code == 201

    def test_active_needs_force(self, client, admin_headers, sample_connection, sample_stream, db_session, fake_redis):
        url = f"{URL}/{sample_connection.connection_id}"
        events = f"cdc:bank:tenant:{sample_connection.source_id}:shop:users"
        fake_redis.set(events, "events")

        refused = client.delete(url, headers=admin_headers)
        assert refused.status_code == 400
        assert "Cannot delete active" in refused.json()["detail"]
        assert fake_redis.get(events)

        assert client.delete(url, params={"force": True}, headers=admin_headers).status_code == 204
        db_session.refresh(sample_stream)
        assert sample_stream.is_enabled is False
        assert fake_redis.get(events) is None
        [(_, message)] = fake_redis.published
        assert json.loads(message)["action"] == "stop-streaming"

    def test_events_stay_while_another_connection_reads_the_source(
        self, client, admin_headers, make_connection, fake_redis
    ):
        paused = make_connection("paused")
        make_connection("active")
        events = f"cdc:bank:tenant:{paused.source_id}:shop:users"
        fake_redis.set(events, "events")

        assert client.delete(f"{URL}/{paused.connection_id}", headers=admin_headers).status_code == 204
        assert fake_redis.get(events)

    def test_replication_slots_of_postgres_are_dropped(
        self, client, admin_headers, make_source, make_connector, make_connection, db_session
    ):
        source = make_source(make_connector("source", "postgres"), source_name="Orders PostgreSQL")
        connection = make_connection("paused", source_id=source.source_id)

        assert client.delete(f"{URL}/{connection.connection_id}", headers=admin_headers).status_code == 204

        slots = db_session.query(CaptureSlot).filter_by(source_id=source.source_id).all()
        assert slots and {s.status for s in slots} == {"dropping"}

    def test_requires_permission(self, client, user_headers, sample_connection):
        assert client.delete(f"{URL}/{sample_connection.connection_id}", headers=user_headers).status_code == 403
