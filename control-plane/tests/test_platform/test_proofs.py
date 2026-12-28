"""Comparisons by schedule, their history and alerts, and single rows that are sent to a copy again."""
import json
import uuid
from datetime import datetime, timedelta, timezone

import pytest

from app.models.connection import Connection, Stream
from app.models.platform import PlatformJob
from app.models.proofs import ProofRun, ProofSchedule
from app.models.system import Alert
from app.services.platform import privacy_proof, proof_history, proof_repair, proof_rows, proof_stream
from app.services.platform.proof_history import following, judge

CLEAN = {"source_rows": 5, "lake_rows": 5, "missing": 0, "extra": 0, "different": 0, "duplicates": 0, "unconfirmed": 0, "copy": "iceberg", "columns_skipped": []}


@pytest.mark.parametrize("more, verdict, words", [
    ({}, "same", ""),
    ({"columns_skipped": [{"column": "_cdc_ts", "reason": "the writer adds it"}]}, "same", ""),
    ({"missing": 2, "different": 1}, "differs", "2 missing, 1 different"),
    ({"unconfirmed": 3}, "uncertain", "3 rows"),
    ({"source_rows": 0, "lake_rows": 0}, "same", ""),
    ({"source_rows": 0, "lake_rows": 0, "since": "2026-12-25T00:00:00Z"}, "partly", "nothing was compared"),
    ({"truncated": True}, "uncertain", "time was over"),
    ({"columns_skipped": [{"column": "shape", "reason": "changed by a step"}]}, "partly", "1 columns (shape)"),
    ({"not_judged": 4}, "partly", "4 rows"),
    ({"fields_not_in_copy": 1}, "partly", "1 fields"),
    ({"copy": "qdrant", "versions_compared": False}, "partly", "text of the documents"),
    ({"copy": "qdrant", "versions_compared": True}, "same", ""),
    ({"missing": 2, "repair": {"sent": 2, "fixed": 2, "left": 0, "reason": ""}}, "repaired", "right now"),
    ({"missing": 2, "not_judged": 1, "repair": {"sent": 2, "fixed": 2, "left": 0, "reason": ""}}, "partly", "right now. Not compared: 1 rows"),
    ({"missing": 2, "columns_skipped": [{"column": "shape", "reason": "changed by a step"}], "repair": {"sent": 2, "fixed": 2, "left": 0}}, "partly", "1 columns (shape)"),
    ({"missing": 2, "repair": {"sent": 6, "fixed": 1, "left": 1, "reason": "the queue is full"}}, "differs", "the queue is full"),
    ({"missing": 2, "unconfirmed": 9, "repair": {"sent": 2, "fixed": 2, "left": 0}}, "uncertain", "other rows"),
])
def test_only_a_complete_comparison_is_green(more, verdict, words):
    found = judge({**CLEAN, **more})
    assert found.verdict == verdict and words in found.reason


def test_missed_times_are_not_made_up_for():
    start = datetime(2026, 12, 1, 3, tzinfo=timezone.utc)
    assert following(start, 24, start) == start + timedelta(days=1)
    assert following(start, 24, start + timedelta(days=9, hours=5)) == start + timedelta(days=10)


@pytest.fixture
def lake(db, world):
    conn = world.connect(world.destination("iceberg"))
    db.commit()
    return conn


def end(db, job, status="succeeded", error=None, **result):
    job.status, job.error, job.finished_at = status, error, datetime.now(timezone.utc)
    job.result = {**CLEAN, **result} if status == "succeeded" else {}
    db.commit()
    assert proof_history.finish(db) == 1


def alerts(db, conn, kind=proof_history.DIFFERS):
    return db.query(Alert).filter(Alert.connection_id == conn.connection_id, Alert.alert_type == kind, Alert.resolved.is_(False)).all()


def test_a_schedule_runs_alerts_and_clears(db, world, api, lake):
    body = {"connection_id": str(lake.connection_id), "table_ref": "Sales.People", "every_hours": 24}
    made = api.asks("POST", "/proofs/schedules", json=body)
    assert made.status_code == 201, made.text
    assert proof_history.start_due(db) == 1
    assert proof_history.start_due(db) == 0  # the next one is tomorrow
    job = db.query(PlatformJob).filter(PlatformJob.kind == "proof").one()
    row = db.query(ProofSchedule).one()
    assert row.next_at > datetime.now(timezone.utc) + timedelta(hours=23)

    end(db, job, missing=3)
    assert proof_history.finish(db) == 0  # once
    [alert] = alerts(db, lake)
    assert "sales.people" in alert.title and "3 missing" in alert.message and alert.severity == "error"
    [listed] = api.asks("GET", "/proofs/schedules").json()
    assert listed["last"]["verdict"] == "differs" and listed["connection_name"] == lake.connection_name

    row.options = {"recent": {"time_column": "at", "hours": 48}}
    row.next_at = datetime.now(timezone.utc)
    db.commit()
    assert proof_history.start_due(db) == 1
    recent = db.query(PlatformJob).filter(PlatformJob.status == "queued").one()
    assert recent.payload == {"recent": {"time_column": "at", "hours": 48}}
    end(db, recent)
    assert alerts(db, lake)  # looking at two days clears nothing that the whole table showed

    end(db, privacy_proof.queue(db, world.bank, "sales.people", lake.connection_id))
    assert not alerts(db, lake)
    history = api.asks("GET", f"/proofs/runs?connection_id={lake.connection_id}").json()
    assert [r["verdict"] for r in history] == ["same", "same", "differs"] and history[2]["counts"]["missing"] == 3

    assert api.asks("DELETE", f"/proofs/schedules/{row.proof_schedule_id}").status_code == 204
    db.expire_all()
    assert db.query(ProofRun).count() == 3


def test_rows_that_were_loaded_again_are_told_also_when_others_cannot_be_judged(db, world, lake):
    end(db, privacy_proof.queue(db, world.bank, "sales.people", lake.connection_id), missing=2, not_judged=1, repair={"sent": 2, "fixed": 2, "left": 0})
    assert db.query(ProofRun).one().verdict == "partly"
    [alert] = alerts(db, lake)
    assert "loaded again" in alert.title and alert.severity == "warning"


def test_what_could_not_be_compared_is_told(db, world, lake):
    row = world.add(ProofSchedule(bank_id=world.bank, connection_id=lake.connection_id, table_ref="sales.gone", every_hours=1, options={}))
    world.db.commit()
    from app.models.platform import ModuleSetting
    assert proof_history.start_due(db) == 0 and not alerts(db, lake, proof_history.NOT_COMPARED)  # the module is off
    world.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=world.bank))
    db.commit()
    assert proof_history.start_due(db) == 0
    [alert] = alerts(db, lake, proof_history.NOT_COMPARED)
    assert "does not fill" in alert.message
    assert db.query(ProofRun).one().verdict == "failed"
    row.table_ref, row.next_at, lake.status = "sales.people", datetime.now(timezone.utc), "paused"
    db.commit()
    assert proof_history.start_due(db) == 0 and db.query(ProofRun).count() == 1  # a paused copy is behind on purpose


def test_requests_that_make_no_sense(db, world, api, lake):
    good = {"connection_id": str(lake.connection_id), "table_ref": "sales.people"}
    assert api.asks("POST", "/proofs/schedules", json={**good, "every_hours": 24, "recent": {"time_column": "at", "hours": 24}}).status_code == 422
    assert api.asks("POST", "/proofs/runs", json={**good, "connection_id": str(uuid.uuid4())}).status_code == 409
    other = {"destination_id": str(uuid.uuid4()), "schema": "public", "table": "people"}
    assert api.asks("POST", "/proofs/runs", json={**good, "other": other}).status_code == 409
    assert api.asks("POST", "/proofs/runs", json={**good, "other": other, "repair": True}).status_code == 422
    assert api.asks("POST", "/proofs/runs", json=good).status_code == 202
    again = api.asks("POST", "/proofs/runs", json=good)
    assert again.status_code == 409 and "already" in again.json()["detail"]
    [table] = api.asks("GET", "/proofs/tables").json()
    assert table["why_not"] is None and table["read_whole"] is True


class Redis:
    """As much of a stream as the positions need."""

    def __init__(self, entries, last, oldest=None):
        self.entries, self.last, self.oldest = entries, last, oldest

    def xinfo_groups(self, _):
        return [{"name": "w", "last-delivered-id": self.last}]

    def xpending(self, *_):
        return {"pending": 1 if self.oldest else 0, "min": self.oldest}

    def xrevrange(self, _, max, count):
        limit = proof_stream.order(max.lstrip("("))
        found = [(i, f) for i, f in reversed(self.entries) if (proof_stream.order(i) < limit if max[0] == "(" else proof_stream.order(i) <= limit)]
        return found[:count]


def message(n, **more):
    return f"{n}-0", {"task": json.dumps({"epoch": 1, "safe_pos": [n, 0, 0], **more})}


def test_a_position_counts_once_everything_before_it_is_written():
    entries = [message(1), message(2), ("3-0", {"task": json.dumps({"type": "replay"})}), message(4), message(5)]
    assert proof_stream.written(Redis(entries, "5-0"), "k").safe_pos == [5, 0, 0]
    assert proof_stream.written(Redis(entries, "5-0", "4-0"), "k").safe_pos == [2, 0, 0]
    assert proof_stream.written(Redis(entries, "2-0"), "k").safe_pos == [2, 0, 0]
    assert proof_stream.written(Redis(entries, "5-0", "1-0"), "k") is None
    assert proof_stream.handled(Redis(entries, "5-0"), "k", "5-0")
    assert not proof_stream.handled(Redis(entries, "5-0", "4-0"), "k", "4-0")
    assert not proof_stream.handled(Redis(entries, "4-0"), "k", "5-0")


def test_rows_are_sent_like_changes(monkeypatch):
    from types import SimpleNamespace
    source = SimpleNamespace(connector_definition=SimpleNamespace(connector_type="postgres"), config={})
    stream = SimpleNamespace(source_schema_name="src", source_table_name="people")
    asked = []
    monkeypatch.setattr(proof_rows, "read", lambda *a: asked.append(a) or [{"id": 1, "name": "x"}])
    rows = [{"key": {"id": 1}, "look": ["1"]}, {"key": {"id": 2}, "look": ["2"]}, {"key": {"id": 3}, "delete": True}]
    events = proof_repair._events(source, stream, rows, ["id"], [], [5, 0, 0], proof_stream.Mark(1, [7, 0, 0]))
    assert asked[0][4] == [["1"], ["2"]]
    # A delete was decided before the newest message, so it may not win over it. 2 is gone meanwhile: its delete is on its way.
    assert [(e["op"], e["pk"], e["pos"]) for e in events] == [("DELETE", {"id": 3}, [5, 0, 0]), ("UPDATE", {"id": 1}, [7, 0, 0])]


def test_old_writers_and_paused_connections_take_no_rows(db, world):
    old = world.connect(world.destination("postgres", {"snapshot_mode": "inline"}))
    paused = world.connect(world.destination("clickhouse", {"connect": {}}), status="paused")
    db.commit()
    for conn, words in ((old, "older one"), (paused, "running")):
        with pytest.raises(privacy_proof.CannotProve, match=words):
            proof_repair.check(db, conn.connection_id, "sales.people")
    assert db.query(Stream).join(Connection).filter(Connection.connection_id == old.connection_id).count() == 1
