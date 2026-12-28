"""Destinations API against PostgreSQL: create, read, change, delete, checks and figures."""
import json
from unittest.mock import MagicMock
from uuid import uuid4

import pytest

from app.models.auth import AuditLog
from app.models.connection import Connection
from app.models.source_destination import Destination
from app.utils.crypto import decrypt_secret

from ..api_fixtures import DESTINATION_PASSWORD

URL = "/api/v1/destinations"


@pytest.fixture
def new_destination(postgres_dest_connector):
    return {
        "destination_name": "New PostgreSQL Dest",
        "connector_definition_id": str(postgres_dest_connector.connector_id),
        "connector_version": "1.0.0",
        "host": "new-postgres.example.com",
        "port": 5432,
        "database_name": "new_db",
        "schema_name": "public",
        "username": "new_user",
        "password": "new_password",
        "ssl_enabled": True,
        "ssl_config": {"ssl_mode": "verify-ca", "ssl_key": "private"},
    }


@pytest.fixture
def make_connection(db_session, sample_source, sample_destination, sample_tenant):
    def make(status):
        connection = Connection(
            connection_name=f"Uses the destination ({status})", source_id=sample_source.source_id,
            destination_id=sample_destination.destination_id, sync_mode="cdc", sync_type="CDC",
            status=status, sub_tenant_id=sample_tenant)
        db_session.add(connection)
        db_session.commit()
        return connection
    return make


@pytest.fixture
def server(client, made_up_servers, monkeypatch):
    """Replaces the PostgreSQL server that a destination points to."""
    connect = MagicMock()
    monkeypatch.setattr("psycopg2.connect", connect)
    return connect


class TestListDestinations:
    def test_list(self, client, admin_headers, sample_destination):
        response = client.get(URL, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["total"] == 1
        destination = data["destinations"][0]
        assert destination["destination_id"] == str(sample_destination.destination_id)
        assert (destination["destination_name"], destination["status"]) == ("Reporting PostgreSQL", "draft")
        assert destination["password"] == "********"
        assert "password_encrypted" not in response.text

    @pytest.mark.parametrize("query, found", [
        ("status=draft", 1), ("status=active", 0), ("search=reporting", 1), ("search=nothing", 0),
        ("connector_type=postgresql", 1), ("connector_type=iceberg", 0),
    ])
    def test_filters(self, client, admin_headers, sample_destination, query, found):
        data = client.get(f"{URL}?{query}", headers=admin_headers).json()

        assert data["total"] == len(data["destinations"]) == found

    def test_filter_by_connector(self, client, admin_headers, sample_destination, make_destination, make_connector):
        lake = make_connector("destination", "iceberg")
        make_destination(lake, destination_name="Lake")
        data = client.get(f"{URL}?connector_definition_id={lake.connector_id}", headers=admin_headers).json()

        assert [d["destination_name"] for d in data["destinations"]] == ["Lake"]

    def test_pagination(self, client, admin_headers, make_destination, postgres_dest_connector):
        for number in range(3):
            make_destination(postgres_dest_connector, destination_name=f"Destination {number}")
        data = client.get(f"{URL}?page=2&page_size=2", headers=admin_headers).json()

        assert (data["page"], data["page_size"], data["total"], data["total_pages"]) == (2, 2, 3, 2)
        assert len(data["destinations"]) == 1

    def test_other_tenants_see_nothing(self, client, stranger_headers, sample_destination):
        assert client.get(URL, headers=stranger_headers).json()["total"] == 0

    def test_requires_auth(self, client):
        assert client.get(URL).status_code == 403  # FastAPI's answer when the header is missing
        assert client.get(URL, headers={"Authorization": "Bearer wrong"}).status_code == 401


class TestCreateDestination:
    def test_create(self, client, admin_headers, new_destination, sample_tenant, db_session):
        response = client.post(URL, json=new_destination, headers=admin_headers)

        assert response.status_code == 201
        data = response.json()
        assert (data["destination_name"], data["host"]) == ("New PostgreSQL Dest", "new-postgres.example.com")
        assert (data["status"], data["password"]) == ("draft", "********")
        assert data["sub_tenant_id"] == str(sample_tenant)

        stored = db_session.query(Destination).filter_by(destination_id=data["destination_id"]).one()
        assert "new_password" not in json.dumps(stored.connection_config)
        assert decrypt_secret(stored.connection_config["password_encrypted"]) == "new_password"
        assert stored.ssl_config["ssl_mode"] == "verify-ca"
        assert db_session.query(AuditLog).filter_by(
            action="destination.create", resource_id=stored.destination_id).count() == 1

    def test_create_iceberg(self, client, admin_headers, make_connector, db_session):
        response = client.post(URL, headers=admin_headers, json={
            "destination_name": "Lake", "connector_version": "1.0.0",
            "connector_definition_id": str(make_connector("destination", "iceberg").connector_id),
            "config": {"catalog_uri": "http://catalog:19120/iceberg", "aws_secret_access_key": "hidden"},
        })

        assert response.status_code == 201
        assert "hidden" not in response.text
        read = client.get(f"{URL}/{response.json()['destination_id']}", headers=admin_headers)
        assert read.json()["connection_config"] == {"catalog_uri": "http://catalog:19120/iceberg"}

    def test_type_without_a_worker(self, client, admin_headers, new_destination, make_connector):
        body = {**new_destination, "connector_definition_id": str(make_connector("destination", "db2").connector_id)}
        response = client.post(URL, json=body, headers=admin_headers)

        assert response.status_code == 422
        assert "no worker supports 'db2'" in response.json()["detail"]

    def test_duplicate_name(self, client, admin_headers, new_destination, sample_destination):
        body = {**new_destination, "destination_name": sample_destination.destination_name}
        response = client.post(URL, json=body, headers=admin_headers)

        assert response.status_code == 400
        assert "already exists" in response.json()["detail"]

    def test_unknown_connector(self, client, admin_headers, new_destination):
        body = {**new_destination, "connector_definition_id": str(uuid4())}

        assert client.post(URL, json=body, headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, new_destination):
        assert client.post(URL, json=new_destination, headers=user_headers).status_code == 403


class TestGetDestination:
    def test_get(self, client, user_headers, sample_destination):
        response = client.get(f"{URL}/{sample_destination.destination_id}", headers=user_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["destination_id"] == str(sample_destination.destination_id)
        assert (data["host"], data["password"]) == ("postgres.example.com", "********")
        assert "password_encrypted" not in response.text

    def test_not_found(self, client, admin_headers):
        assert client.get(f"{URL}/{uuid4()}", headers=admin_headers).status_code == 404

    def test_other_tenant(self, client, stranger_headers, sample_destination):
        response = client.get(f"{URL}/{sample_destination.destination_id}", headers=stranger_headers)

        assert response.status_code == 404

    def test_requires_auth(self, client, sample_destination):
        assert client.get(f"{URL}/{sample_destination.destination_id}").status_code == 403


class TestUpdateDestination:
    def test_update(self, client, admin_headers, sample_destination, db_session):
        body = {"destination_name": "Renamed", "host": "updated.example.com", "port": 5433,
                "status": "active", "password": "changed"}
        response = client.patch(f"{URL}/{sample_destination.destination_id}", json=body, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["destination_name"], data["host"], data["port"], data["status"]) == (
            "Renamed", "updated.example.com", 5433, "active")
        db_session.refresh(sample_destination)
        assert decrypt_secret(sample_destination.connection_config["password_encrypted"]) == "changed"

    def test_partial(self, client, admin_headers, sample_destination, db_session):
        response = client.patch(f"{URL}/{sample_destination.destination_id}", json={"status": "inactive"}, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["status"], data["host"]) == ("inactive", "postgres.example.com")
        db_session.refresh(sample_destination)
        assert decrypt_secret(sample_destination.connection_config["password_encrypted"]) == DESTINATION_PASSWORD

    def test_a_tunnel_is_refused_and_a_stored_one_can_be_taken_away(self, client, admin_headers, sample_destination, db_session):
        url = f"{URL}/{sample_destination.destination_id}"
        tunnel = {"tunnel_host": "jump.example.com", "tunnel_password": "hidden"}
        for body in ({"ssh_config": tunnel}, {"config": {"ssh_config": tunnel}}):
            refused = client.patch(url, json=body, headers=admin_headers)
            assert refused.status_code == 422 and "tunnel" in refused.json()["detail"] and "hidden" not in refused.text

        sample_destination.connection_config = {**sample_destination.connection_config, "ssh_config": tunnel}
        db_session.commit()
        assert client.patch(url, json={"status": "inactive"}, headers=admin_headers).status_code == 200
        db_session.refresh(sample_destination)
        assert sample_destination.ssh_config == tunnel
        assert client.patch(url, json={"ssh_config": {}}, headers=admin_headers).status_code == 200
        db_session.refresh(sample_destination)
        assert "ssh_config" not in sample_destination.connection_config

    def test_not_found(self, client, admin_headers):
        assert client.patch(f"{URL}/{uuid4()}", json={"status": "inactive"}, headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, sample_destination):
        response = client.patch(f"{URL}/{sample_destination.destination_id}", json={"status": "inactive"}, headers=user_headers)

        assert response.status_code == 403


class TestDeleteDestination:
    def test_delete(self, client, admin_headers, sample_destination, new_destination):
        url = f"{URL}/{sample_destination.destination_id}"

        assert client.delete(url, headers=admin_headers).status_code == 204

        assert client.get(url, headers=admin_headers).status_code == 404
        # The name can be used again.
        body = {**new_destination, "destination_name": "Reporting PostgreSQL"}
        assert client.post(URL, json=body, headers=admin_headers).status_code == 201

    def test_destination_in_use(self, client, admin_headers, sample_destination, make_connection):
        make_connection("active")
        response = client.delete(f"{URL}/{sample_destination.destination_id}", headers=admin_headers)

        assert response.status_code == 400
        assert "1 active connection" in response.json()["detail"]

    def test_not_found(self, client, admin_headers):
        assert client.delete(f"{URL}/{uuid4()}", headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, sample_destination):
        assert client.delete(f"{URL}/{sample_destination.destination_id}", headers=user_headers).status_code == 403


class TestConnectionTesting:
    def test_success(self, client, admin_headers, sample_destination, server, db_session):
        response = client.post(f"{URL}/{sample_destination.destination_id}/test-connection", headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["status"] == "success"
        assert data["latency_ms"] >= 0
        asked = server.call_args.kwargs
        assert (asked["host"], asked["dbname"], asked["user"]) == ("postgres.example.com", "reports", "writer")
        assert asked["password"] == DESTINATION_PASSWORD
        db_session.refresh(sample_destination)
        assert sample_destination.connection_test_status == "success"
        assert sample_destination.status == "draft"  # it is not known yet whether it can be written to

    def test_failure(self, client, admin_headers, sample_destination, server, db_session):
        server.side_effect = OSError("no route to host")
        response = client.post(f"{URL}/{sample_destination.destination_id}/test-connection", headers=admin_headers)

        assert response.status_code == 200
        assert response.json()["status"] == "failed"
        db_session.refresh(sample_destination)
        assert "no route to host" in sample_destination.connection_test_error

    def test_other_settings_are_not_saved(self, client, admin_headers, sample_destination, server, db_session):
        body = {"host": "override.example.com", "port": 5433, "username": "other", "password": "other_password"}
        response = client.post(f"{URL}/{sample_destination.destination_id}/test-connection", json=body, headers=admin_headers)

        assert response.status_code == 200
        asked = server.call_args.kwargs
        assert (asked["host"], asked["port"], asked["user"], asked["password"]) == (
            "override.example.com", 5433, "other", "other_password")
        assert asked["dbname"] == "reports"
        db_session.refresh(sample_destination)
        assert sample_destination.host == "postgres.example.com"
        assert sample_destination.connection_test_status is None

    def test_not_found(self, client, admin_headers, server):
        assert client.post(f"{URL}/{uuid4()}/test-connection", headers=admin_headers).status_code == 404
        server.assert_not_called()

    def test_write_permissions(self, client, admin_headers, sample_destination, server, db_session):
        url = f"{URL}/{sample_destination.destination_id}"
        client.post(f"{url}/test-connection", headers=admin_headers)
        response = client.post(f"{url}/validate-write-permissions", headers=admin_headers)

        assert response.status_code == 200
        assert response.json()["has_write_permissions"] is True
        # It can be reached and written to, so it is ready.
        db_session.refresh(sample_destination)
        assert sample_destination.status == "active"

    def test_no_write_permissions(self, client, admin_headers, sample_destination, server, db_session):
        cursor = server.return_value.cursor.return_value.__enter__.return_value
        cursor.execute.side_effect = RuntimeError("permission denied for schema public")
        response = client.post(f"{URL}/{sample_destination.destination_id}/validate-write-permissions", headers=admin_headers)

        assert response.json()["has_write_permissions"] is False
        assert "permission denied" in response.json()["message"]


class TestDestinationStatistics:
    def test_nothing_reported(self, client, admin_headers, sample_destination):
        data = client.get(f"{URL}/{sample_destination.destination_id}/stats", headers=admin_headers).json()

        assert data["destination_id"] == str(sample_destination.destination_id)
        assert data["destination_name"] == "Reporting PostgreSQL"
        assert (data["total_connections"], data["active_connections"]) == (0, 0)
        assert data["changes_applied"] is None and data["last_commit_at"] is None

    def test_what_the_sinks_reported(self, client, admin_headers, sample_destination, make_connection, fake_redis):
        for status, applied in (("active", 40), ("paused", 2)):
            connection = make_connection(status)
            fake_redis.set(f"fusion:sink:stats:{connection.connection_id}", json.dumps({"events_applied": applied}))
        data = client.get(f"{URL}/{sample_destination.destination_id}/stats", headers=admin_headers).json()

        assert (data["total_connections"], data["active_connections"], data["changes_applied"]) == (2, 1, 42)
