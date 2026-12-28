"""Connections API against PostgreSQL: start, pause, load again, figures and streams."""
import json
from datetime import datetime, timezone
from uuid import uuid4

import pytest

from app.models.connection import Stream
from app.models.monitoring import InitialLoadCheckpoint, WorkerHeartbeat

URL = "/api/v1/connections"


def commands(fake_redis):
    """What the capture workers were told to do."""
    return [json.loads(message)["action"] for channel, message in fake_redis.published if channel == "fusion:commands"]


@pytest.fixture
def make_checkpoint(db_session, sample_connection, sample_stream):
    def make(**fields):
        checkpoint = InitialLoadCheckpoint(**{
            "connection_id": sample_connection.connection_id, "stream_id": sample_stream.stream_id,
            "source_table": "users", "started_at": datetime(2026, 1, 1, 12, 0, tzinfo=timezone.utc), **fields})
        db_session.add(checkpoint)
        db_session.commit()
    return make


class TestActivate:
    def test_activate(self, client, admin_headers, make_connection, db_session, fake_redis, capture_worker):
        capture_worker.up = True
        connection = make_connection("draft")
        response = client.post(f"{URL}/{connection.connection_id}/activate", json={"validate_first": True}, headers=admin_headers)

        assert response.status_code == 200
        assert response.json()["status"] == "active"
        db_session.refresh(connection)
        assert connection.status == "active"
        assert connection.initial_load_started_at is not None
        assert commands(fake_redis) == ["start-streaming"]
        assert [url.rsplit("/", 1)[1] for url in capture_worker.asked] == ["start-streaming"]

    @pytest.mark.parametrize("switched_on, status", [("", 409), ("postgres", 409), ("mongodb,mysql,postgres", 200)])
    def test_somebody_must_load_the_tables(self, client, admin_headers, make_connection, make_destination, postgres_dest_connector,
                                           db_session, fake_redis, monkeypatch, switched_on, status):
        """The transform worker does no first loads. Without the capture worker the destination would stay empty."""
        monkeypatch.setattr("app.config.settings.CAPTURE_FIRST_LOAD", switched_on)
        destination = make_destination(postgres_dest_connector, destination_name="Written by the transform worker",
                                       connection_config={"host": "postgres.example.com", "snapshot_mode": "transform_worker"})
        connection = make_connection("draft", destination_id=destination.destination_id)
        db_session.add(Stream(connection_id=connection.connection_id, stream_name="users", sync_mode="cdc", source_schema_name="shop",
                              source_table_name="users", destination_table_name="users", primary_keys=["id"]))
        db_session.commit()

        answer = client.post(f"{URL}/{connection.connection_id}/activate", headers=admin_headers)

        assert answer.status_code == status
        db_session.refresh(connection)
        assert connection.status == ("active" if status == 200 else "draft")
        assert "fusion:transforms:high" not in fake_redis.lists
        if status == 409:
            assert "add mysql to CAPTURE_FIRST_LOAD" in answer.json()["detail"] and fake_redis.published == []

    def test_already_active(self, client, admin_headers, sample_connection, fake_redis):
        response = client.post(f"{URL}/{sample_connection.connection_id}/activate", headers=admin_headers)

        assert response.status_code == 200
        assert "already active" in response.json()["message"]
        assert fake_redis.published == []

    def test_failed_destination_check_stops_it(self, client, admin_headers, make_connection, sample_destination, db_session):
        sample_destination.connection_test_status = "failed"
        sample_destination.connection_test_error = "no route to host"
        db_session.commit()
        response = client.post(f"{URL}/{make_connection('draft').connection_id}/activate", headers=admin_headers)

        assert response.status_code == 400
        assert "no route to host" in response.json()["detail"]

    def test_failed_source_check_stops_it(self, client, admin_headers, make_connection, sample_source, monkeypatch):
        connection = make_connection("draft")
        monkeypatch.setattr("app.utils.db_tester.test_connection", lambda **asked: (False, "Access denied", None))
        checked = client.post(f"/api/v1/sources/{sample_source.source_id}/test-connection", headers=admin_headers)
        assert checked.status_code == 200

        assert client.post(f"{URL}/{connection.connection_id}/activate", headers=admin_headers).status_code == 400

    def test_scheduled_connections_cannot_run(self, client, admin_headers, make_connection):
        connection = make_connection("draft", sync_type="SCHEDULED", sync_mode="full_refresh")

        assert client.post(f"{URL}/{connection.connection_id}/activate", headers=admin_headers).status_code == 409


class TestPauseAndResume:
    def test_pause_then_resume(self, client, admin_headers, sample_connection, db_session, fake_redis):
        url = f"{URL}/{sample_connection.connection_id}"

        paused = client.post(f"{url}/pause", headers=admin_headers)
        assert (paused.status_code, paused.json()["status"]) == (200, "paused")
        db_session.refresh(sample_connection)
        assert sample_connection.status == "paused"

        resumed = client.post(f"{url}/resume", headers=admin_headers)
        assert (resumed.status_code, resumed.json()["status"]) == (200, "active")
        db_session.refresh(sample_connection)
        assert sample_connection.status == "active"
        assert commands(fake_redis) == ["stop-streaming", "start-streaming"]

    @pytest.mark.parametrize("status, action", [("draft", "pause"), ("draft", "resume"), ("active", "resume")])
    def test_wrong_status(self, client, admin_headers, make_connection, fake_redis, status, action):
        response = client.post(f"{URL}/{make_connection(status).connection_id}/{action}", headers=admin_headers)

        assert response.status_code == 400
        assert f"status '{status}'" in response.json()["detail"]
        assert fake_redis.published == []

    @pytest.mark.parametrize("action", ["activate", "pause", "resume", "trigger-sync", "retry-initial-load"])
    def test_requires_permission(self, client, user_headers, sample_connection, action):
        assert client.post(f"{URL}/{sample_connection.connection_id}/{action}", headers=user_headers).status_code == 403


class TestRestartStreaming:
    def test_needs_a_worker(self, client, admin_headers, sample_connection, fake_redis):
        response = client.post(f"{URL}/{sample_connection.connection_id}/trigger-sync", headers=admin_headers)

        assert response.status_code == 503
        assert fake_redis.published == []

    def test_restart(self, client, admin_headers, sample_connection, db_session, fake_redis):
        db_session.add(WorkerHeartbeat(worker_id="worker-0", worker_type="cdc", status="running",
                                       last_heartbeat_at=datetime.now(timezone.utc)))
        db_session.commit()
        response = client.post(f"{URL}/{sample_connection.connection_id}/trigger-sync", headers=admin_headers)

        assert response.status_code == 200
        assert commands(fake_redis) == ["start-streaming"]
        assert "fusion:transforms:high" not in fake_redis.lists  # nothing is copied twice

    def test_paused_connection(self, client, admin_headers, make_connection):
        response = client.post(f"{URL}/{make_connection('paused').connection_id}/trigger-sync", headers=admin_headers)

        assert response.status_code == 409


class TestFirstLoad:
    def test_load_again(self, client, admin_headers, sample_connection, db_session, fake_redis):
        """A PostgreSQL destination that is written directly: the CDC consumer sees by itself that a load is wanted."""
        sample_connection.initial_load_completed = True
        db_session.commit()
        url = f"{URL}/{sample_connection.connection_id}"

        response = client.post(f"{url}/retry-initial-load", headers=admin_headers)

        assert (response.status_code, response.json()["status"]) == (202, "enqueued")
        db_session.refresh(sample_connection)
        assert sample_connection.initial_load_completed is False
        assert client.get(f"{url}/initial-load/status", headers=admin_headers).json()["phase"] == "enqueued"
        assert "fusion:transforms:high" not in fake_redis.lists

    def test_a_loaded_connection_still_resumes_without_a_loader(self, client, admin_headers, make_connection, make_destination, postgres_dest_connector, db_session):
        """An installation that moves to the capture worker step by step: what is loaded goes on, and nothing else starts."""
        destination = make_destination(postgres_dest_connector, destination_name="Older", connection_config={"host": "h", "snapshot_mode": "transform_worker"})
        connection = make_connection("paused", destination_id=destination.destination_id, initial_load_completed=True)
        tables = [Stream(connection_id=connection.connection_id, stream_name=name, sync_mode="cdc", source_schema_name="shop", source_table_name=name,
                         destination_table_name=name, primary_keys=["id"]) for name in ("users", "added later")]
        db_session.add_all(tables[:1])
        db_session.flush()
        db_session.add_all(InitialLoadCheckpoint(connection_id=connection.connection_id, stream_id=tables[0].stream_id, source_table="users", chunk_seq=part,
                                                 status="completed") for part in (0, 1))
        db_session.commit()
        url = f"{URL}/{connection.connection_id}"
        assert client.post(f"{url}/resume", headers=admin_headers).status_code == 200
        assert client.post(f"{url}/retry-initial-load", headers=admin_headers).status_code == 409
        assert client.post(f"{url}/pause", headers=admin_headers).status_code == 200
        db_session.add(tables[1])
        db_session.commit()
        assert client.post(f"{url}/resume", headers=admin_headers).status_code == 409

    def test_an_active_connection_that_nobody_loads_is_not_created(self, client, admin_headers, sample_source, make_destination, postgres_dest_connector):
        destination = make_destination(postgres_dest_connector, destination_name="Nobody", connection_config={"host": "h", "snapshot_mode": "transform_worker"})
        body = {"connection_name": "Not loaded", "source_id": str(sample_source.source_id), "destination_id": str(destination.destination_id), "status": "active"}
        for _ in range(2):  # the second time it is not "already there"
            answer = client.post(URL, json=body, headers=admin_headers)
            assert (answer.status_code, "CAPTURE_FIRST_LOAD" in str(answer.json()["detail"])) == (409, True)

    def test_progress(self, client, admin_headers, sample_connection, make_checkpoint):
        make_checkpoint(chunk_seq=0, status="completed", rows_written=100, rows_estimated=100)
        make_checkpoint(chunk_seq=1, status="running", rows_written=50, rows_estimated=100)
        url = f"{URL}/{sample_connection.connection_id}/initial-load/progress"
        data = client.get(url, headers=admin_headers).json()

        assert (data["phase"], data["rows_written"], data["rows_estimated"]) == ("running", 150, 200)
        assert data["progress_pct"] == 75.0
        assert data["throughput_rows_per_sec"] is not None and data["eta_seconds"] is not None
        assert [p["progress_pct"] for p in data["partitions"]] == [100.0, 50.0]

    def test_runs(self, client, admin_headers, sample_connection, make_checkpoint):
        url = f"{URL}/{sample_connection.connection_id}/runs"
        assert client.get(url, headers=admin_headers).json() == []

        make_checkpoint(status="completed", rows_written=100,
                        completed_at=datetime(2026, 1, 1, 12, 1, tzinfo=timezone.utc))
        [run] = client.get(url, headers=admin_headers).json()
        assert (run["run_type"], run["status"], run["records_inserted"], run["duration"]) == (
            "initial_load", "completed", 100, 60)
        assert run["tables"][0]["table_name"] == "users"


class TestStatistics:
    def test_nothing_reported(self, client, admin_headers, sample_connection, sample_stream):
        response = client.get(f"{URL}/{sample_connection.connection_id}/stats", headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert data["connection_id"] == str(sample_connection.connection_id)
        assert (data["total_streams"], data["active_streams"]) == (1, 1)
        assert data["total_rows_synced"] is None and data["events_per_hour"] is None
        assert data["lag_seconds"] is None and data["lag_events"] is None
        assert data["initial_load_failed"] is False

    def test_what_the_sink_reported(self, client, admin_headers, sample_connection, make_checkpoint, fake_redis):
        fake_redis.set(f"fusion:sink:stats:{sample_connection.connection_id}", json.dumps({
            "events_applied": 42, "events_last_hour": 7, "commits": 3, "errors": 1, "last_error": "timeout",
            "last_commit_at": "2026-01-02T03:04:05Z"}))
        make_checkpoint(status="failed")
        data = client.get(f"{URL}/{sample_connection.connection_id}/stats", headers=admin_headers).json()

        assert (data["total_rows_synced"], data["events_per_hour"], data["commits"]) == (42, 7, 3)
        assert (data["sink_errors"], data["sink_last_error"]) == (1, "timeout")
        assert (data["lag_events"], data["lag_seconds"]) == (0, 0.0)
        assert data["last_commit_at"].startswith("2026-01-02T03:04:05")
        assert data["initial_load_failed"] is True


class TestStreamManagement:
    PRODUCTS = {
        "stream_name": "products", "source_schema_name": "shop", "source_table_name": "products",
        "destination_table_name": "products", "primary_keys": ["product_id"],
    }

    def test_add(self, client, admin_headers, sample_connection):
        response = client.post(f"{URL}/{sample_connection.connection_id}/streams", json=self.PRODUCTS, headers=admin_headers)

        assert response.status_code == 201
        data = response.json()
        assert (data["stream_name"], data["source_table_name"]) == ("products", "products")
        assert data["destination_schema_name"] == "public"  # from the destination
        assert data["is_enabled"] is True

    def test_choice_of_columns_is_refused(self, client, admin_headers, sample_connection, sample_stream):
        """No worker applies it, so every column would be copied."""
        streams = f"{URL}/{sample_connection.connection_id}/streams"
        chosen = {"selected_columns": ["product_id", "price"]}

        assert client.post(streams, json={**self.PRODUCTS, **chosen}, headers=admin_headers).status_code == 422
        assert client.patch(f"{streams}/{sample_stream.stream_id}", json=chosen, headers=admin_headers).status_code == 422

    def test_list(self, client, admin_headers, sample_connection, sample_stream):
        client.post(f"{URL}/{sample_connection.connection_id}/streams", json=self.PRODUCTS, headers=admin_headers)
        url = f"{URL}/{sample_connection.connection_id}/streams"

        assert [s["source_table_name"] for s in client.get(url, headers=admin_headers).json()] == ["products", "users"]
        second = client.get(url, params={"page": 2, "page_size": 1}, headers=admin_headers).json()
        assert [s["source_table_name"] for s in second] == ["users"]

    def test_update(self, client, admin_headers, sample_connection, sample_stream, db_session):
        # Not started yet. The steps of a started connection need a check first (test_transform_checks.py).
        sample_connection.status, sample_connection.initial_load_started_at = "draft", None
        db_session.commit()
        steps = {"transforms": [{"id": "1", "type": "mask", "column": "email"}]}
        body = {"is_enabled": False, "destination_table_name": "people", "transform_steps": steps}
        response = client.patch(f"{URL}/{sample_connection.connection_id}/streams/{sample_stream.stream_id}",
                                json=body, headers=admin_headers)

        assert response.status_code == 200
        data = response.json()
        assert (data["is_enabled"], data["destination_table_name"]) == (False, "people")
        db_session.refresh(sample_stream)
        assert sample_stream.transform_overrides == steps

    def test_source_table_cannot_change(self, client, admin_headers, sample_connection, sample_stream):
        response = client.patch(f"{URL}/{sample_connection.connection_id}/streams/{sample_stream.stream_id}",
                                json={"source_table_name": "other"}, headers=admin_headers)

        assert response.status_code == 422

    def test_delete(self, client, admin_headers, sample_connection, sample_stream):
        url = f"{URL}/{sample_connection.connection_id}/streams"

        assert client.delete(f"{url}/{sample_stream.stream_id}", headers=admin_headers).status_code == 204
        assert client.get(url, headers=admin_headers).json() == []

    def test_not_found(self, client, admin_headers, sample_connection):
        url = f"{URL}/{sample_connection.connection_id}/streams/{uuid4()}"

        assert client.patch(url, json={"is_enabled": False}, headers=admin_headers).status_code == 404
        assert client.delete(url, headers=admin_headers).status_code == 404

    def test_requires_permission(self, client, user_headers, sample_connection, sample_stream):
        url = f"{URL}/{sample_connection.connection_id}/streams"

        assert client.post(url, json=self.PRODUCTS, headers=user_headers).status_code == 403
        assert client.delete(f"{url}/{sample_stream.stream_id}", headers=user_headers).status_code == 403
