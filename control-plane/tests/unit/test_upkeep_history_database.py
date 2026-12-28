"""History of tables and one step, against a real PostgreSQL. Set UPKEEP_TEST_DATABASE_URL as for test_upkeep_database.py."""
import os
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path
from uuid import uuid4

import pytest

URL = os.environ.get("UPKEEP_TEST_DATABASE_URL")
if not URL:
    pytest.skip("UPKEEP_TEST_DATABASE_URL is not set", allow_module_level=True)
os.environ["DATABASE_URL"] = URL
sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from fastapi import FastAPI  # noqa: E402
from fastapi.testclient import TestClient  # noqa: E402

from app.api.platform import lake_internal, upkeep  # noqa: E402
from app.auth.dependencies import CurrentUser, get_current_user  # noqa: E402
from app.database import SessionLocal  # noqa: E402
from app.models.capture_choices import CaptureTableReload  # noqa: E402
from app.models.connection import Connection, Stream  # noqa: E402
from app.models.connector import ConnectorDefinition  # noqa: E402
from app.models.platform import ColumnTag, Evidence, LakeTableStat, ModuleSetting, PlatformJob, TableRule  # noqa: E402
from app.models.source_destination import Destination, Source  # noqa: E402
from app.models.system import Alert  # noqa: E402
from app.services.platform import access_tables, policy_bundle, privacy_tables, upkeep_history as history  # noqa: E402
from app.services.platform import upkeep_retention as retention, upkeep_scheduler as scheduler  # noqa: E402
from app.services.platform.upkeep_models import LakeRetention, LakeTableHistory  # noqa: E402

REF = "sales.orders"
PATH = f"/api/v1/upkeep/tables/{REF}/history"


def kind_of(db, name, category):
    row = db.query(ConnectorDefinition).filter(ConnectorDefinition.connector_type == name, ConnectorDefinition.category == category).first()
    if row is None:
        row = ConnectorDefinition(connector_name=f"{name} {uuid4().hex}", connector_type=name, category=category, latest_version="1")
        db.add(row)
        db.flush()
    return row.connector_id


class Shop:
    """One customer who copies one MySQL table into a lake."""

    def __init__(self, catalog=None, steps=None):
        self.db, self.bank, user = SessionLocal(), uuid4(), uuid4()
        self.dest = Destination(destination_name="lake", connector_definition_id=kind_of(self.db, "iceberg", "destination"), connector_version="1", bank_id=self.bank,
                                connection_config=catalog or {"catalog_type": "nessie", "nessie_uri": f"http://{uuid4().hex}.example.com:19120", "warehouse": "lake"})
        source = Source(source_name="db", host="h", port=3306, database_name="d", username="u", password_encrypted=b"", bank_id=self.bank,
                        connector_definition_id=kind_of(self.db, "mysql", "source"), connector_version="1")
        self.db.add_all([self.dest, source, ModuleSetting(module="upkeep", enabled=True, options={}, bank_id=self.bank)])
        self.db.flush()
        self.conn = Connection(connection_name="shop", source_id=source.source_id, destination_id=self.dest.destination_id, bank_id=self.bank, status="active",
                               sync_mode="cdc", sync_type="continuous", initial_load_completed=True)
        self.db.add(self.conn)
        self.db.flush()
        self.stream = Stream(connection_id=self.conn.connection_id, stream_name="orders", source_table_name="orders", destination_table_name="orders",
                             destination_schema_name="sales", sync_mode="cdc", is_enabled=True, transform_overrides={"transforms": steps} if steps else None)
        self.db.add(self.stream)
        self.db.commit()
        app = FastAPI()
        app.include_router(upkeep.router, prefix="/api/v1/upkeep")
        app.include_router(lake_internal.router, prefix="/api/v1/internal/lake")
        app.dependency_overrides[get_current_user] = lambda: CurrentUser(user, "u", "u@example.com", self.bank, None, True, [], [])
        self.http = TestClient(app)

    def ask(self, method, path, want=200, **body):
        got = self.http.request(method, path, **({"json": body} if body else {}))
        assert got.status_code == want, got.text
        self.db.expire_all()
        return got.json() if got.content else None

    def sink(self):
        return self.ask("GET", f"/api/v1/internal/lake/connections/{self.conn.connection_id}/destination")

    def jobs(self, *kinds):
        self.db.expire_all()
        scheduler.queue_due(self.db)
        return {(j.kind, j.table_ref) for j in self.db.query(PlatformJob).filter(PlatformJob.bank_id == self.bank, PlatformJob.status == "queued")
                if not kinds or j.kind in kinds}

    def finish(self, kind, ref, ok=True, ago=0, **result):
        now = datetime.now(timezone.utc) - timedelta(minutes=ago)
        for job in self.db.query(PlatformJob).filter(PlatformJob.bank_id == self.bank, PlatformJob.kind == kind, PlatformJob.table_ref == ref,
                                                     PlatformJob.status == "queued"):
            job.status, job.finished_at, job.result, job.error = "succeeded" if ok else "failed", now, result, None if ok else "the lake is gone"
        self.db.commit()

    def row(self):
        self.db.expire_all()
        return self.db.query(LakeTableHistory).filter(LakeTableHistory.connection_id == self.conn.connection_id).one()

    def alerts(self, kind):
        self.db.expire_all()
        return self.db.query(Alert).filter(Alert.connection_id == self.conn.connection_id, Alert.alert_type == kind, Alert.resolved.is_(False)).all()

    def reloads(self):
        self.db.expire_all()
        return self.db.query(CaptureTableReload).filter(CaptureTableReload.stream_id == self.stream.stream_id).count()


@pytest.fixture
def shop():
    made = []

    def make(**kw):
        made.append(Shop(**kw))
        return made[-1]

    yield make
    for s in made:
        s.db.rollback()
        s.conn.is_deleted = True  # queue_due looks at every customer
        s.db.commit()
        s.db.close()


HIST = ("history", f"{REF}_history")


def test_nothing_changes_for_a_connection_without_a_choice(shop):
    s = shop()
    told = s.sink()
    assert told["one_step"] is False and told["history"] == {}
    assert s.ask("GET", PATH) == {"mode": "off", "history_table": f"{REF}_history", "refused": {}, "since": None, "taken": True, "begins": False,
                                  "reload_due": False, "last_run": None}
    assert not s.jobs("history")


def test_the_job_runs_from_the_moment_the_lake_writer_knows(shop):
    s = shop()
    out = s.ask("PUT", PATH, mode="beside")
    assert (out["mode"], out["taken"], out["begins"]) == ("beside", False, True)
    assert s.db.query(Evidence).filter(Evidence.chain_id == s.bank, Evidence.kind == "history_change").count() == 1
    assert HIST not in s.jobs()
    assert s.sink()["history"] == {REF: {"mode": "beside", "run": 1}}
    assert HIST in s.jobs()
    job = s.db.query(PlatformJob).filter(PlatformJob.bank_id == s.bank, PlatformJob.kind == "history").one()
    assert job.lock_key == f"{s.dest.destination_id}:{REF}"  # never together with an erasure or a compaction of the table
    s.finish(*HIST, more=True)
    assert HIST in s.jobs()  # at once
    s.finish(*HIST, more=False)
    assert s.ask("GET", PATH)["begins"] is False
    assert s.jobs("history") == set() and ("expire", f"{REF}_changes") in s.jobs()
    s.finish("expire", f"{REF}_changes")
    s.db.query(PlatformJob).filter(PlatformJob.bank_id == s.bank, PlatformJob.kind == "history").update(
        {"finished_at": datetime.now(timezone.utc) - timedelta(minutes=6)})
    s.db.commit()
    assert HIST in s.jobs()


def test_the_beginning_is_not_removed_before_the_history_has_it(shop):
    s = shop()
    s.db.add_all([TableRule(table_ref=REF, bank_id=s.bank, destination_id=s.dest.destination_id, upkeep={}),
                  LakeTableStat(table_ref=REF, destination_id=s.dest.destination_id, bank_id=s.bank, snapshots=1, measured_at=datetime.now(timezone.utc))])
    s.db.commit()
    s.ask("PUT", PATH, mode="beside")
    s.sink()
    assert ("expire", REF) not in s.jobs() and ("waste", REF) in s.jobs()
    row = s.row()
    row.taken_at -= timedelta(hours=1)
    s.db.commit()
    s.finish(*HIST, more=False)
    s.jobs()
    assert s.row().settled_at is not None
    due = s.jobs()
    assert ("expire", REF) in due and ("measure", f"{REF}_history") in due and ("measure", f"{REF}_changes") not in due


def test_after_switching_off_the_rest_is_written_and_then_it_is_quiet(shop):
    s = shop()
    s.ask("PUT", PATH, mode="beside")
    s.sink()
    s.jobs()
    s.finish(*HIST, more=False)
    s.ask("PUT", PATH, mode="off")
    assert s.sink()["history"] == {} and s.row().run == 2
    row = s.row()
    row.taken_at -= timedelta(hours=1)
    s.db.query(PlatformJob).filter(PlatformJob.bank_id == s.bank).update({"finished_at": datetime.now(timezone.utc) - timedelta(hours=1),
                                                                          "created_at": datetime.now(timezone.utc) - timedelta(hours=2)})
    s.db.commit()
    assert HIST in s.jobs()
    s.finish(*HIST, ago=10, more=False)
    assert s.jobs("history") == set() and s.row().settled_at is not None


def test_leaving_instead_loads_the_table_again_but_not_too_early(shop):
    s = shop()
    assert "stands still" in s.ask("PUT", PATH, 422, mode="instead")["detail"]
    s.ask("PUT", PATH, mode="instead", confirm=True)
    s.sink()
    assert "loaded again" in s.ask("PUT", PATH, 422, mode="beside")["detail"]
    s.ask("PUT", PATH, mode="beside", confirm=True)
    s.jobs()
    assert s.reloads() == 0 and s.row().reload_due  # the rows would still go into the history alone
    s.sink()
    s.conn.status = "paused"
    s.db.commit()
    s.jobs()
    assert s.reloads() == 0 and len(s.alerts(history.STALE)) == 1
    s.conn.status = "active"
    s.db.commit()
    s.jobs()
    assert s.reloads() == 1 and not s.row().reload_due and not s.alerts(history.STALE)


def test_a_failure_is_told_and_taken_back(shop):
    s = shop()
    s.ask("PUT", PATH, mode="beside")
    s.sink()
    s.jobs()
    s.finish(*HIST, ok=False)
    s.jobs()
    (alert,) = s.alerts(history.FAILED)
    assert alert.severity == "critical" and "the lake is gone" in alert.message and REF in alert.title
    s.db.query(PlatformJob).filter(PlatformJob.bank_id == s.bank, PlatformJob.kind == "history").update(
        {"finished_at": datetime.now(timezone.utc) - timedelta(minutes=6)})
    s.db.commit()
    s.jobs()
    s.finish(*HIST, more=False)
    s.jobs()
    assert not s.alerts(history.FAILED)


def test_what_cannot_be_kept(shop):
    s3t = shop(catalog={"catalog_type": "s3tables", "warehouse": "arn:aws:s3tables:eu-west-1:123456789012:bucket/b", "aws_access_key_id": "a",
                        "aws_secret_access_key": "b"})
    assert "Amazon S3 Tables" in s3t.ask("PUT", PATH, 409, mode="beside")["detail"]
    split = shop(steps=[{"type": "json_flatten_child", "column": "lines", "child_table": "lines"}])
    assert set(split.ask("GET", PATH)["refused"]) == {"instead"}
    split.ask("PUT", PATH, mode="beside")
    shared = shop()
    twin = Connection(connection_name="twin", source_id=shared.conn.source_id, destination_id=shared.conn.destination_id, bank_id=shared.bank, status="active",
                      sync_mode="cdc", sync_type="continuous")
    shared.db.add(twin)
    shared.db.flush()
    shared.db.add(Stream(connection_id=twin.connection_id, stream_name="x", source_table_name="o2", destination_table_name="orders",
                         destination_schema_name="sales", sync_mode="cdc", is_enabled=True))
    shared.db.commit()
    assert "Several connections" in shared.ask("PUT", PATH, 409, mode="beside")["detail"]


def test_what_protects_a_table_protects_its_history(shop):
    s = shop()
    s.db.add_all([ColumnTag(table_ref=REF, column_name="Email", tag="personal", set_by="person", confirmed=True, bank_id=s.bank),
                  TableRule(table_ref=REF, bank_id=s.bank, destination_id=s.dest.destination_id, region="in", person_key="email", upkeep={}),
                  LakeTableStat(table_ref=f"{REF}_history", destination_id=s.dest.destination_id, bank_id=s.bank, column_bytes={"email": 1, "_valid_from": 1},
                                measured_at=datetime.now(timezone.utc))])
    s.db.commit()
    s.ask("PUT", PATH, mode="beside")
    s.sink()
    for copy in (f"{REF}_history", f"{REF}_changes"):
        assert access_tables.load(s.db, s.bank)[copy].tags == {"email": {"personal"}}
        bundled = policy_bundle.build(s.db, s.bank)["tables"][copy]
        assert bundled["region"] == "in" and bundled["tags"] == {"email": ["personal"]}
    # The erasure of the table covers the copies, so they are no gaps in it.
    assert set(privacy_tables.survey(s.db, s.bank)) == {REF}
    listed = s.ask("GET", "/api/v1/upkeep/tables")
    assert {t["table_ref"] for t in listed} == {REF, f"{REF}_history"}


def test_the_age_limit_of_a_table_holds_for_its_history(shop):
    s = shop()
    s.db.add_all([TableRule(table_ref=REF, bank_id=s.bank, destination_id=s.dest.destination_id, retention_days=30, upkeep={}),
                  LakeRetention(table_ref=REF, bank_id=s.bank, time_column="day", preview={}, approved_days=30, approved_destination_id=s.dest.destination_id,
                                approved_at=datetime.now(timezone.utc))])
    s.db.commit()
    s.ask("PUT", PATH, mode="beside")
    s.sink()
    assert s.jobs("retention") == {("retention", REF), ("retention", f"{REF}_history")}
    job = s.db.query(PlatformJob).filter(PlatformJob.bank_id == s.bank, PlatformJob.kind == "retention", PlatformJob.table_ref == f"{REF}_history").one()
    job.status = "running"
    s.db.commit()
    assert retention.allowed(s.db, job.job_id) == (True, "")
    s.db.query(TableRule).filter(TableRule.bank_id == s.bank).update({"retention_days": 31})
    s.db.commit()
    assert retention.allowed(s.db, job.job_id)[0] is False


def test_one_step(shop):
    s = shop()
    at = f"/api/v1/upkeep/one-step/{s.conn.connection_id}"
    (row,) = s.ask("GET", "/api/v1/upkeep/one-step")
    assert (row["on"], row["possible"], row["catalog"], row["note"]) == (False, "yes", "Nessie", None)
    assert s.ask("PUT", at, on=True)["on"] is True and s.sink()["one_step"] is True
    assert s.ask("PUT", at, on=False)["on"] is False and s.sink()["one_step"] is False
    assert s.db.query(Evidence).filter(Evidence.chain_id == s.bank, Evidence.kind == "one_step_change").count() == 2
    glue = shop(catalog={"catalog_type": "glue", "warehouse": "s3://b/w", "aws_region": "eu-west-1", "aws_access_key_id": "a", "aws_secret_access_key": "b"})
    assert "AWS Glue" in glue.ask("PUT", f"/api/v1/upkeep/one-step/{glue.conn.connection_id}", 409, on=True)["detail"]
    other = shop()
    other.ask("PUT", at, 404, on=True)  # another customer's connection
