"""Upkeep against a real PostgreSQL. Set UPKEEP_TEST_DATABASE_URL to an empty database after ``alembic upgrade head``."""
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

from app.api.platform import internal, lake_internal, upkeep  # noqa: E402
from app.auth.dependencies import CurrentUser, get_current_user  # noqa: E402
from app.database import SessionLocal  # noqa: E402
from app.models.connector import ConnectorDefinition  # noqa: E402
from app.models.platform import Evidence, LakeTableStat, LegalHold, ModuleSetting, PlatformJob, TableRule, WarehouseQuery  # noqa: E402
from app.models.source_destination import Destination  # noqa: E402
from app.services.platform import evidence, upkeep_retention as retention, upkeep_scheduler as scheduler  # noqa: E402

REF = "sales.orders"
TABLE = f"/api/v1/upkeep/tables/{REF}"
WORK = "/api/v1/internal/platform/jobs"


class Place:
    """One customer with the module on, one Polaris destination and one table that was measured."""

    def __init__(self, options=None, catalog=None):
        self.db, self.bank, self.user = SessionLocal(), uuid4(), uuid4()
        kind = self.db.query(ConnectorDefinition).first()
        if kind is None:
            kind = ConnectorDefinition(connector_name="upkeep test", connector_type="iceberg", category="destination", latest_version="1")
            self.db.add(kind)
            self.db.flush()
        dest = Destination(destination_name="lake", connector_definition_id=kind.connector_id, connector_version="1", bank_id=self.bank,
                           connection_config=catalog or {"catalog_type": "polaris", "catalog_uri": "http://p/api/catalog", "warehouse": "w",
                                                         "s3_endpoint": "http://m:9000", "aws_access_key_id": "a", "aws_secret_access_key": "b"})
        self.db.add_all([dest, ModuleSetting(module="upkeep", enabled=True, options=options or {}, bank_id=self.bank)])
        self.db.commit()
        self.dest = dest.destination_id
        app = FastAPI()
        app.include_router(upkeep.router, prefix="/api/v1/upkeep")
        app.include_router(lake_internal.router, prefix="/api/v1/internal/lake")
        app.include_router(internal.router, prefix="/api/v1/internal/platform")
        app.dependency_overrides[get_current_user] = lambda: CurrentUser(self.user, "u", "u@example.com", self.bank, None, True, [], [])
        self.http = TestClient(app)
        self.measure()

    def ask(self, method, path, want=200, **body):
        got = self.http.request(method, path, **({"json": body} if body or method != "GET" else {}))
        assert got.status_code == want, got.text
        self.db.expire_all()
        return got.json() if got.content else None

    def measure(self, **more):
        self.ask("POST", "/api/v1/internal/lake/stats", 204, **{
            "destination_id": str(self.dest), "bank_id": str(self.bank), "table_ref": REF, "format_version": 2, "snapshot_id": 1,
            "row_count": 5, "total_bytes": 100, "data_files": 1, "small_files": 0, "delete_files": 0, "snapshots": 3,
            "partition_columns": [], "column_bytes": {}, "sequence_number": 4, "key_columns": ["id"], "notes": [],
            "columns": [{"name": "id", "time": False, "sortable": True}, {"name": "made_at", "time": True, "sortable": True}], **more})

    def claim(self, kind):
        # Other customers of the test database may have work too.
        for _ in range(50):
            job = self.ask("POST", f"{WORK}/claim", worker="w", kinds=[kind], lease_seconds=60)
            if job is None or job["bank_id"] == str(self.bank):
                return job
        return None

    def finish(self, job, **result):
        self.ask("POST", f"{WORK}/{job['job_id']}/finish", worker="w", attempt=job["attempt"], ok=True, result=result)

    def allowed(self, job):
        return self.ask("GET", f"/api/v1/internal/lake/retention/allowed?job_id={job['job_id']}")

    def preview(self, rows=12):
        self.ask("POST", f"{TABLE}/retention/preview", 202)
        job = self.claim("retention_preview")
        limit = job["payload"]
        self.ask("POST", "/api/v1/internal/lake/retention/preview", 204, job_id=job["job_id"],
                 preview={"rows": rows, "days": limit["days"], "time_column": limit["time_column"], "before": limit["before"]})
        self.finish(job, rows=rows)

    def due(self):
        scheduler.queue_due(self.db)
        return sorted(k for (k,) in self.db.query(PlatformJob.kind).filter(PlatformJob.bank_id == self.bank, PlatformJob.status == "queued"))


def switched_on():
    p = Place()
    p.ask("PUT", f"{TABLE}/retention", days=30, time_column="made_at")
    p.preview()
    assert p.ask("POST", f"{TABLE}/retention/approve", rows=12)["state"] == "on"
    return p


def test_nothing_is_deleted_before_a_person_has_seen_the_number():
    p = Place()
    assert p.ask("GET", f"{TABLE}/retention")["state"] == "off"
    assert p.ask("PUT", f"{TABLE}/retention", days=30)["state"] == "no_column"
    assert p.ask("GET", f"{TABLE}/retention")["columns"] == ["made_at"]
    p.ask("PUT", f"{TABLE}/retention", 422, days=30, time_column="id")
    assert p.ask("PUT", f"{TABLE}/retention", days=30, time_column="made_at")["state"] == "needs_preview"
    assert "retention" not in p.due()
    p.ask("POST", f"{TABLE}/retention/approve", 409, rows=0)
    p.preview()
    seen = p.ask("GET", f"{TABLE}/retention")
    assert seen["state"] == "ready" and seen["preview"]["rows"] == 12
    p.ask("POST", f"{TABLE}/retention/approve", 409, rows=11)
    assert p.ask("POST", f"{TABLE}/retention/approve", rows=12)["state"] == "on"
    assert "retention" in p.due()
    # The rule did not switch on the rest of upkeep.
    assert p.db.query(TableRule).filter(TableRule.bank_id == p.bank).one().upkeep["enabled"] is False
    assert not {"compact", "remove_orphans", "waste"} & set(p.due())
    job = p.claim("retention")
    assert job["payload"]["time_column"] == "made_at" and job["payload"]["days"] == 30 and p.allowed(job)["allowed"]
    p.finish(job, rows=12)
    kinds = [e.kind for e in p.db.query(Evidence).filter(Evidence.chain_id == p.bank).order_by(Evidence.seq)]
    assert kinds[-1] == "job.retention" and "retention_approved" in kinds and evidence.verify(p.db, p.bank)["ok"]
    assert "retention" not in p.due()  # once a day
    assert list(retention.limits(p.db, p.bank)) == [REF]


@pytest.mark.parametrize("person", [None, "a" * 64])
def test_a_legal_hold_wins(person):
    p = switched_on()
    p.due()
    job = p.claim("retention")
    assert p.allowed(job)["allowed"]
    hold = LegalHold(reason="case", table_ref=REF if person else None, person_hash=person, requested_by=p.user, bank_id=p.bank)
    p.db.add(hold)
    p.db.commit()
    assert p.allowed(job) == {"allowed": False, "reason": "a legal hold touches this table"}
    assert p.ask("GET", f"{TABLE}/retention")["state"] == "held"
    p.finish(job)
    p.db.query(PlatformJob).filter(PlatformJob.bank_id == p.bank).update({"finished_at": datetime.now(timezone.utc) - timedelta(days=2)})
    p.db.commit()
    assert "retention" not in p.due()
    hold.ends_at = datetime.now(timezone.utc)
    p.db.commit()
    assert "retention" in p.due()


def test_every_change_ends_the_approval():
    for change in ({"days": 29, "time_column": "made_at"}, {"days": None, "time_column": "made_at"}, None, "rule"):
        p = switched_on()
        p.due()
        job = p.claim("retention")
        if change == "rule":  # the general rule form writes the days too
            p.db.query(TableRule).filter(TableRule.bank_id == p.bank).update({"retention_days": 5})
            p.db.commit()
        elif change is None:
            p.ask("POST", f"{TABLE}/retention/stop")
        else:
            p.ask("PUT", f"{TABLE}/retention", **change)
        assert not p.allowed(job)["allowed"], change
        assert retention.limits(p.db, p.bank) == {}
    assert not p.allowed({"job_id": str(uuid4())})["allowed"]


def test_the_module_switch_stops_a_run():
    p = switched_on()
    p.due()
    job = p.claim("retention")
    p.db.query(ModuleSetting).filter(ModuleSetting.bank_id == p.bank).update({"enabled": False})
    p.db.commit()
    assert not p.allowed(job)["allowed"]


def test_guard_waste_and_proposal():
    p = Place({"price_per_gb_month": 0.5, "currency": "EUR", "guard_snapshots": 5000})
    p.measure(snapshots=6000, notes=["Something to know"])
    assert p.due() == []  # nobody loads this table and it has no rule
    p.db.add(TableRule(table_ref=REF, destination_id=p.dest, bank_id=p.bank, upkeep={"sort_by": ["id"], "max_snapshots": 0}))
    p.db.commit()
    assert p.due() == ["compact", "expire", "remove_orphans", "waste"]
    job = p.claim("compact")
    assert job["payload"]["sort_by"] == ["id"] and job["payload"]["cold_before_seq"] == 0
    p.finish(job, merged_files=5, merged_bytes=1000, into_bytes=600, snapshot_id="1")
    p.ask("POST", "/api/v1/internal/lake/waste", 204, destination_id=str(p.dest), bank_id=str(p.bank), table_ref=REF, current_bytes=10**10,
          old_bytes=2 * 10**9, old_files=4, unused_bytes=0, unused_files=0, waiting_bytes=0, other_bytes=0, small_bytes=10**9)
    p.db.add_all([WarehouseQuery(engine="trino", external_id=str(uuid4()), started_at=datetime.now(timezone.utc), fingerprint="f",
                                 sql_shape="select * from sales.orders where made_at > ?", readable=True, bank_id=p.bank,
                                 tables=[{"table": REF}]) for _ in range(4)])
    p.db.commit()
    got = p.ask("GET", TABLE)
    assert got["waste"]["old_versions"]["cost_month"] == 1.0 and got["waste"]["small_files"]["bytes"] == 4 * 10**8
    assert got["sort_proposal"]["columns"] == ["made_at"] and got["columns"] == ["id", "made_at"]
    assert "Something to know" in got["reasons"] and got["refused"] == {} and got["catalog"] == "Polaris"


def test_nessie_says_what_it_cannot_do():
    p = Place(catalog={"catalog_type": "nessie", "catalog_uri": "http://n:19120/iceberg", "warehouse": "s3://lake/w",
                       "s3_endpoint": "http://m:9000", "aws_access_key_id": "a", "aws_secret_access_key": "b"})
    got = p.ask("GET", TABLE)
    assert set(got["refused"]) == {"remove_orphans", "upgrade_v3"} and got["guard_snapshots"] == 0
    p.ask("POST", f"{TABLE}/run", 409, kind="remove_orphans")
    p.ask("POST", f"{TABLE}/run", 202, kind="waste")
