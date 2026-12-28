"""Sources API against PostgreSQL: create, read, change, delete, checks, tables, CDC settings, figures."""
import json
from uuid import uuid4

import pytest

from app.config import settings
from app.models.auth import AuditLog
from app.models.connection import Connection
from app.models.source_destination import Source
from app.utils.crypto import decrypt_secret

from ..api_fixtures import SOURCE_PASSWORD

URL = "/api/v1/sources"


@pytest.fixture
def new_source(mysql_source_connector, monkeypatch):
    # It asks for TLS, which only the capture worker honours, as the shipped installations set it up.
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mysql")
    return {
        "source_name": "New MySQL Source",
        "connector_definition_id": str(mysql_source_connector.connector_id),
        "connector_version": "1.0.0",
        "host": "db.example.com",
        "port": 3306,
        "database_name": "mydb",
        "username": "dbuser",
        "password": "dbpass123",
        "ssl_enabled": True,
        "ssl_config": {"ssl_mode": "verify-ca", "ssl_key": "private"},
        "config": {"charset": "utf8mb4"},
    }


@pytest.fixture
def sample_connection(db_session, sample_source, sample_destination, sample_tenant):
    connection = Connection(
        connection_name="Uses the source", source_id=sample_source.source_id,
        destination_id=sample_destination.destination_id, sync_mode="cdc", sync_type="CDC",
        status="active", sub_tenant_id=sample_tenant)
    db_session.add(connection)
    db_session.commit()
    return connection


@pytest.fixture
def connection_test(monkeypatch):
    """Replaces the real connection test. ``calls`` holds the settings it was asked to try."""
    class Tester:
        def __init__(self):
            self.answer, self.calls = (True, "Connected", 12), []

        def __call__(self, **settings):
            self.calls.append(settings)
            return self.answer

    tester = Tester()
    monkeypatch.setattr("app.utils.db_tester.test_connection", tester)
    return tester


class TestListSources:
    def test_list(self, client, admin_headers, sample_source):
        response = client.get(URL, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["total"] == 1
        assert data["sources"][0]["source_id"] == str(sample_source.source_id)
        assert data["sources"][0]["source_name"] == "Orders MySQL"
        assert data["sources"][0]["password"] == "********"

    @pytest.mark.parametrize("query, found", [
        ("status=draft", 1), ("status=active", 0),
        ("connector_type=mysql", 1), ("connector_type=postgres", 0),
        ("search=mysql", 1), ("search=nothing", 0),
    ])
    def test_filters(self, client, admin_headers, sample_source, query, found):
        data = client.get(f"{URL}?{query}", headers=admin_headers).json()

        assert data["total"] == len(data["sources"]) == found

    def test_pagination(self, client, admin_headers, make_source, mysql_source_connector):
        for number in range(3):
            make_source(mysql_source_connector, source_name=f"Source {number}")

        first = client.get(f"{URL}?page=1&page_size=2", headers=admin_headers).json()
        second = client.get(f"{URL}?page=2&page_size=2", headers=admin_headers).json()

        assert (first["page"], first["page_size"], first["total"], first["total_pages"]) == (1, 2, 3, 2)
        assert (len(first["sources"]), len(second["sources"])) == (2, 1)

    def test_other_tenants_see_nothing(self, client, stranger_headers, sample_source):
        assert client.get(URL, headers=stranger_headers).json()["total"] == 0

    def test_requires_auth(self, client):
        assert client.get(URL).status_code == 403  # FastAPI's answer when the header is missing
        assert client.get(URL, headers={"Authorization": "Bearer wrong"}).status_code == 401


class TestCreateSource:
    def test_create(self, client, admin_headers, new_source, sample_tenant, db_session):
        response = client.post(URL, json=new_source, headers=admin_headers)

        assert response.status_code == 201
        data = response.json()
        assert data["source_name"] == "New MySQL Source"
        assert (data["host"], data["port"]) == ("db.example.com", 3306)
        assert data["status"] == "draft"
        assert data["sub_tenant_id"] == str(sample_tenant)
        assert data["connector_definition_type"] == "mysql"
        assert data["password"] == "********"
        assert data["ssl_config"] == {"ssl_mode": "verify-ca"}

        stored = db_session.query(Source).filter_by(source_id=data["source_id"]).one()
        assert "dbpass123" not in stored.password_encrypted
        assert decrypt_secret(stored.password_encrypted) == "dbpass123"
        assert db_session.query(AuditLog).filter_by(action="source.create", resource_id=stored.source_id).count() == 1

    def test_duplicate_name(self, client, admin_headers, new_source, sample_source):
        response = client.post(URL, json={**new_source, "source_name": sample_source.source_name}, headers=admin_headers)

        assert response.status_code == 400
        assert "already exists" in response.json()["detail"]

    def test_unknown_connector(self, client, admin_headers, new_source):
        response = client.post(URL, json={**new_source, "connector_definition_id": str(uuid4())}, headers=admin_headers)

        assert response.status_code == 404
        assert "not found" in response.json()["detail"]

    def test_destination_type_is_no_source(self, client, admin_headers, new_source, postgres_dest_connector):
        body = {**new_source, "connector_definition_id": str(postgres_dest_connector.connector_id)}

        assert client.post(URL, json=body, headers=admin_headers).status_code == 404

    def test_type_without_a_worker(self, client, admin_headers, new_source, make_connector):
        body = {**new_source, "connector_definition_id": str(make_connector("source", "db2").connector_id)}
        response = client.post(URL, json=body, headers=admin_headers)

        assert response.status_code == 422
        assert "no worker supports 'db2'" in response.json()["detail"]

    def test_requires_permission(self, client, user_headers, new_source):
        assert client.post(URL, json=new_source, headers=user_headers).status_code == 403


class TestGetSource:
    def test_get(self, client, user_headers, sample_source):
        response = client.get(f"{URL}/{sample_source.source_id}", headers=user_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["source_id"] == str(sample_source.source_id)
        assert data["host"] == "mysql.example.com"
        assert data["password"] == "********"
        assert sample_source.password_encrypted not in response.text

    def test_not_found(self, client, admin_headers):
        assert client.get(f"{URL}/{uuid4()}", headers=admin_headers).status_code == 404

    def test_other_tenant(self, client, stranger_headers, sample_source):
        assert client.get(f"{URL}/{sample_source.source_id}", headers=stranger_headers).status_code == 404

    def test_requires_auth(self, client, sample_source):
        assert client.get(f"{URL}/{sample_source.source_id}").status_code == 403


class TestUpdateSource:
    def test_update(self, client, admin_headers, sample_source, db_session):
        body = {"source_name": "Updated MySQL Source", "host": "new.example.com", "port": 3307, "password": "changed"}
        response = client.patch(f"{URL}/{sample_source.source_id}", json=body, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["source_name"], data["host"], data["port"]) == ("Updated MySQL Source", "new.example.com", 3307)
        db_session.refresh(sample_source)
        assert decrypt_secret(sample_source.password_encrypted) == "changed"

    def test_partial(self, client, admin_headers, make_source, mysql_source_connector, db_session):
        source = make_source(mysql_source_connector, config={"charset": "utf8mb4", "server_id": 7})
        body = {"status": "active", "config": {"server_id": 8}}
        response = client.patch(f"{URL}/{source.source_id}", json=body, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["status"], data["source_name"], data["host"]) == ("active", "Orders MySQL", "mysql.example.com")
        assert data["config"] == {"charset": "utf8mb4", "server_id": 8}
        db_session.refresh(source)
        assert decrypt_secret(source.password_encrypted) == SOURCE_PASSWORD

    def test_name_of_another_source(self, client, admin_headers, sample_source, make_source, mysql_source_connector):
        make_source(mysql_source_connector, source_name="Taken")
        response = client.patch(f"{URL}/{sample_source.source_id}", json={"source_name": "Taken"}, headers=admin_headers)

        assert response.status_code == 400

    def test_not_found(self, client, admin_headers):
        assert client.patch(f"{URL}/{uuid4()}", json={"source_name": "X"}, headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, sample_source):
        response = client.patch(f"{URL}/{sample_source.source_id}", json={"source_name": "X"}, headers=user_headers)

        assert response.status_code == 403


class TestDeleteSource:
    def test_delete(self, client, admin_headers, sample_source, new_source, db_session, fake_redis):
        url = f"{URL}/{sample_source.source_id}"
        fake_redis.set(f"cdc:bank:tenant:{sample_source.source_id}:shop:orders", "events")
        fake_redis.set("cdc:bank:tenant:another-source:shop:orders", "events")

        assert client.delete(url, headers=admin_headers).status_code == 204

        assert client.get(url, headers=admin_headers).status_code == 404
        db_session.refresh(sample_source)
        assert sample_source.is_deleted and sample_source.deleted_at
        assert list(fake_redis.values) == ["cdc:bank:tenant:another-source:shop:orders"]
        # The name can be used again.
        again = client.post(URL, json={**new_source, "source_name": "Orders MySQL"}, headers=admin_headers)
        assert again.status_code == 201

    def test_source_in_use(self, client, admin_headers, sample_source, sample_connection):
        response = client.delete(f"{URL}/{sample_source.source_id}", headers=admin_headers)

        assert response.status_code == 400
        assert "1 active connection" in response.json()["detail"]

    def test_not_found(self, client, admin_headers):
        assert client.delete(f"{URL}/{uuid4()}", headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, sample_source):
        assert client.delete(f"{URL}/{sample_source.source_id}", headers=user_headers).status_code == 403


class TestConnectionTesting:
    def test_success(self, client, admin_headers, sample_source, connection_test, db_session):
        response = client.post(f"{URL}/{sample_source.source_id}/test-connection", headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["status"], data["message"], data["latency_ms"]) == ("success", "Connected", 12)
        asked = connection_test.calls[0]
        assert (asked["connector_type"], asked["host"], asked["password"]) == ("mysql", "mysql.example.com", SOURCE_PASSWORD)
        db_session.refresh(sample_source)
        assert sample_source.connection_test_status == "success"
        assert sample_source.connection_test_at is not None
        assert sample_source.status == "draft"  # its tables are not known yet

    def test_failure(self, client, admin_headers, sample_source, connection_test, db_session):
        connection_test.answer = (False, "Access denied", None)
        response = client.post(f"{URL}/{sample_source.source_id}/test-connection", headers=admin_headers)

        assert response.status_code == 200
        assert response.json()["status"] == "failure"
        assert response.json()["error_details"] == "Access denied"
        db_session.refresh(sample_source)
        assert sample_source.connection_test_error == "Access denied"

    def test_other_settings_are_not_saved(self, client, admin_headers, sample_source, connection_test, db_session):
        body = {"host": "override.example.com", "port": 3307, "database_name": "other", "password": "other_password"}
        response = client.post(f"{URL}/{sample_source.source_id}/test-connection", json=body, headers=admin_headers)

        assert response.status_code == 200
        asked = connection_test.calls[0]
        assert (asked["host"], asked["port"], asked["database_name"]) == ("override.example.com", 3307, "other")
        assert (asked["username"], asked["password"]) == ("reader", "other_password")
        db_session.refresh(sample_source)
        assert sample_source.host == "mysql.example.com"
        assert sample_source.connection_test_status is None

    def test_not_found(self, client, admin_headers, connection_test):
        assert client.post(f"{URL}/{uuid4()}/test-connection", headers=admin_headers).status_code == 404
        assert connection_test.calls == []


COLUMN = {"column_name": "id", "data_type": "int", "is_nullable": False, "is_primary_key": True}


class TestSchemaDiscovery:
    @pytest.fixture
    def tables(self, monkeypatch):
        found = {"schemas": [{"schema_name": "shop", "tables": [
            {"schema_name": "shop", "table_name": name, "table_type": "BASE TABLE", "row_count": 5,
             "columns": [COLUMN], "primary_keys": ["id"]} for name in ("orders", "users")]}]}
        monkeypatch.setattr("app.api.sources._discover_mysql", lambda *args: found)

    def test_discover(self, client, admin_headers, sample_source, tables, connection_test, db_session):
        url = f"{URL}/{sample_source.source_id}"
        client.post(f"{url}/test-connection", headers=admin_headers)
        response = client.post(f"{url}/discover-schemas", headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["total_schemas"], data["total_tables"]) == (1, 2)
        assert [t["table_name"] for t in data["schemas"][0]["tables"]] == ["orders", "users"]
        # It can be reached and has tables, so it is ready.
        db_session.refresh(sample_source)
        assert sample_source.status == "active"

        saved = client.get(f"{url}/schemas?search=ORD", headers=admin_headers).json()
        assert saved["total"] == 1
        assert (saved["tables"][0]["table_name"], saved["tables"][0]["primary_key"]) == ("orders", "id")

    def test_a_failed_search_says_why_and_keeps_the_tables(self, client, admin_headers, sample_source, tables, monkeypatch):
        url = f"{URL}/{sample_source.source_id}"
        client.post(f"{url}/discover-schemas", headers=admin_headers)

        def unreachable(*args):
            raise OSError("no route to host")
        monkeypatch.setattr("app.api.sources._discover_mysql", unreachable)
        response = client.post(f"{url}/discover-schemas", headers=admin_headers)

        assert response.status_code == 422
        assert "no route to host" in response.json()["detail"]
        assert client.get(f"{url}/schemas", headers=admin_headers).json()["total"] == 2

    def test_table_schema(self, client, admin_headers, sample_source, monkeypatch):
        monkeypatch.setattr("app.api.sources._get_table_schema", lambda **asked: {
            "schema_name": asked["schema_name"], "table_name": asked["table_name"],
            "columns": [COLUMN], "primary_keys": ["id"]})
        response = client.post(f"{URL}/{sample_source.source_id}/table-schema",
                               json={"schema_name": "shop", "table_name": "users"}, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["schema_name"], data["table_name"], data["primary_keys"]) == ("shop", "users", ["id"])
        assert data["columns"][0]["column_name"] == "id"


class TestCDCConfiguration:
    BODY = {"enable_cdc": True, "replication_method": "binlog", "replication_config": {"server_id": 1}}

    def _set_and_read(self, client, headers, source):
        url = f"{URL}/{source.source_id}/cdc-config"
        response = client.post(url, json=self.BODY, headers=headers)
        assert response.status_code == 200
        assert response.json()["cdc_status"] == "configured"
        return client.get(url, headers=headers).json()

    def test_configure(self, client, admin_headers, sample_source):
        saved = self._set_and_read(client, admin_headers, sample_source)

        assert saved["enable_cdc"] is True
        assert saved["replication_method"] == "binlog"
        assert saved["replication_config"] == {"server_id": 1}

    def test_configure_a_source_with_other_settings(self, client, admin_headers, make_source, mysql_source_connector):
        source = make_source(mysql_source_connector, config={"charset": "utf8mb4"})

        assert self._set_and_read(client, admin_headers, source)["enable_cdc"] is True

    def test_not_configured(self, client, admin_headers, sample_source):
        data = client.get(f"{URL}/{sample_source.source_id}/cdc-config", headers=admin_headers).json()

        assert (data["enable_cdc"], data["cdc_status"]) == (False, "not_configured")

    def test_type_without_cdc(self, client, admin_headers, make_source, make_connector):
        source = make_source(make_connector("source", "mysql", supports_cdc=False))
        response = client.post(f"{URL}/{source.source_id}/cdc-config", json=self.BODY, headers=admin_headers)

        assert response.status_code == 400

    def test_requires_permission(self, client, user_headers, sample_source):
        response = client.post(f"{URL}/{sample_source.source_id}/cdc-config", json=self.BODY, headers=user_headers)

        assert response.status_code == 403


class TestSourceStatistics:
    def test_nothing_reported(self, client, admin_headers, sample_source):
        data = client.get(f"{URL}/{sample_source.source_id}/stats", headers=admin_headers).json()

        assert data["source_id"] == str(sample_source.source_id)
        assert (data["total_connections"], data["active_connections"]) == (0, 0)
        assert data["changes_applied"] is None and data["last_commit_at"] is None

    def test_what_the_sink_reported(self, client, admin_headers, sample_source, sample_connection, fake_redis):
        fake_redis.set(f"fusion:sink:stats:{sample_connection.connection_id}",
                       json.dumps({"events_applied": 42, "last_commit_at": "2026-01-02T03:04:05Z"}))
        data = client.get(f"{URL}/{sample_source.source_id}/stats", headers=admin_headers).json()

        assert (data["total_connections"], data["active_connections"], data["changes_applied"]) == (1, 1, 42)
        assert data["last_commit_at"].startswith("2026-01-02T03:04:05")
