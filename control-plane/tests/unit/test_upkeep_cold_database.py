"""Cheaper storage classes, against a real PostgreSQL. Set UPKEEP_TEST_DATABASE_URL as for test_upkeep_database.py."""
import os

import pytest

if not os.environ.get("UPKEEP_TEST_DATABASE_URL"):
    pytest.skip("UPKEEP_TEST_DATABASE_URL is not set", allow_module_level=True)

from test_upkeep_history_database import REF, shop  # noqa: E402,F401

from app.models.platform import Evidence, ModuleSetting, PlatformJob  # noqa: E402
from app.services.platform import upkeep_cold as cold  # noqa: E402

PATH = f"/api/v1/upkeep/tables/{REF}/storage"
INTERNAL = "/api/v1/internal/lake"
GB = 10**9


def count(shop, provider="s3", offline=0, current=None, old=0):
    shop.ask("POST", f"{INTERNAL}/waste", 204, destination_id=str(shop.dest.destination_id), bank_id=str(shop.bank), table_ref=REF, old_files=0, unused_files=0,
             **{f"{k}_bytes": 0 for k in ("current", "old", "unused", "waiting", "other", "small")},
             storage=provider and {"provider": provider, "offline_files": offline, "current": current or {"STANDARD": {"files": 10, "bytes": 100 * GB}},
                                   "rest": {"STANDARD": {"files": 1, "bytes": GB}}, "old": {"90": {"files": 5, "bytes": old}}, "by_column": "made_at"})


def running(shop, kind):
    shop.db.expire_all()
    job = shop.db.query(PlatformJob).filter(PlatformJob.bank_id == shop.bank, PlatformJob.kind == kind, PlatformJob.status == "queued").one()
    job.status = "running"
    shop.db.commit()
    return job


def test_from_the_proposal_to_the_move(shop):
    s = shop()
    s.jobs()
    assert s.ask("GET", PATH)["measured_at"] is None
    s.ask("PUT", PATH, 422, days=90, storage_class="STANDARD_IA")  # the storage is not known yet
    count(s, old=50 * GB)
    seen = s.ask("GET", PATH)
    assert seen["proposal"]["days"] == 90 and seen["proposal"]["saves_month"] is None and seen["classes"][0]["cost_month"] is None

    setting = s.db.query(ModuleSetting).filter(ModuleSetting.bank_id == s.bank, ModuleSetting.module == "upkeep").one()
    setting.options = {"price_per_gb_month": 0.023, "currency": "EUR", "classes": {"STANDARD_IA": {"store": 0.0125, "read": 0.01, "move": 0.01}, "NEARLINE": "x"}}
    s.db.commit()
    seen = s.ask("GET", PATH)
    assert seen["proposal"]["saves_month"] == pytest.approx(0.525) and seen["classes"][0]["cost_month"] == pytest.approx(2.323)
    assert [c["name"] for c in seen["choices"]] == ["STANDARD_IA", "ONEZONE_IA", "GLACIER_IR"]

    s.ask("PUT", PATH, 422, days=90, storage_class="GLACIER")
    s.ask("PUT", PATH, 422, days=90)
    assert s.ask("PUT", PATH, days=90, storage_class="STANDARD_IA")["state"] == "needs_preview"
    s.ask("POST", f"{PATH}/approve", 409, files=5)
    s.ask("POST", f"{PATH}/preview", 202)
    s.ask("POST", f"{PATH}/preview", 409)
    assert s.ask("GET", PATH)["state"] == "previewing"
    job = running(s, cold.PREVIEW)
    assert job.payload["days"] == 90 and job.payload["class"] == "STANDARD_IA" and job.payload["keep_days"]
    s.ask("POST", f"{INTERNAL}/cold/preview", 204, job_id=str(job.job_id), preview={"days": 90, "class": "STANDARD_IA", "files": 5, "bytes": 50 * GB})
    job.status = "succeeded"
    s.db.commit()
    seen = s.ask("GET", PATH)
    assert seen["state"] == "ready" and seen["preview"]["worth_below"] == 1.05 and seen["preview"]["read_all_cost"] == 0.5
    assert not s.jobs(cold.RUN)  # nothing moves before the yes
    s.ask("POST", f"{PATH}/approve", 409, files=4)
    assert s.ask("POST", f"{PATH}/approve", files=5)["state"] == "on"
    assert s.jobs(cold.RUN) == {(cold.RUN, REF)}

    job = running(s, cold.RUN)
    allowed = f"{INTERNAL}/cold/allowed?job_id={job.job_id}"
    assert s.ask("GET", allowed)["allowed"]
    assert s.ask("POST", f"{PATH}/stop")["state"] == "ready"
    assert not s.ask("GET", allowed)["allowed"]
    kinds = {e.kind for e in s.db.query(Evidence).filter(Evidence.subject == REF, Evidence.kind.like("cold%"))}
    assert kinds == {"cold_change", "cold_approved", "cold_stopped"}


def on(s):
    count(s, old=50 * GB)
    s.ask("PUT", PATH, days=90, storage_class="GLACIER_IR")
    row = cold.find(s.db, s.bank, s.dest.destination_id, REF)
    row.approved_days, row.approved_class, row.approved_at = 90, "GLACIER_IR", cold._now()
    s.db.commit()


def test_runs_and_alerts(shop):
    s = shop()
    on(s)
    assert s.jobs(cold.RUN)
    s.finish(cold.RUN, REF, more=True)
    assert s.jobs(cold.RUN), "there are more files, so the next part follows at once"
    s.finish(cold.RUN, REF, ok=False)
    assert not s.jobs(cold.RUN) and len(s.alerts(cold.FAILED)) == 1
    s.finish(cold.RUN, REF, ok=False)
    row = s.db.query(PlatformJob).filter(PlatformJob.bank_id == s.bank, PlatformJob.kind == cold.RUN).order_by(PlatformJob.created_at.desc()).first()
    row.finished_at = cold._now() - cold.AGAIN
    s.db.commit()
    assert s.jobs(cold.RUN), "tried again after an hour"
    s.finish(cold.RUN, REF)
    assert not s.jobs(cold.RUN) and not s.alerts(cold.FAILED)
    # another class ends the approval
    assert s.ask("PUT", PATH, days=90, storage_class="STANDARD_IA")["state"] == "needs_preview"


def test_files_in_an_archive(shop):
    s = shop()
    count(s, offline=3, current={"DEEP_ARCHIVE": {"files": 3, "bytes": GB}})
    assert s.alerts(cold.OFFLINE)[0].severity == "critical" and s.ask("GET", PATH)["classes"][-1]["offline"]
    count(s)
    assert not s.alerts(cold.OFFLINE)


def test_merging_looks_at_classes_only_when_needed(shop):
    s = shop()
    from app.services.platform import upkeep_facts as facts
    known = lambda: facts.find(s.db, s.bank, s.dest.destination_id, REF)  # noqa: E731
    assert cold.look_at_classes(known(), False)
    count(s)
    assert not cold.look_at_classes(known(), False) and cold.look_at_classes(known(), True)
    count(s, current={"STANDARD_IA": {"files": 1, "bytes": 1}})
    assert cold.look_at_classes(known(), False)


def test_storage_without_classes(shop):
    s = shop()
    count(s, provider=None)
    assert "no storage classes" in s.ask("GET", PATH)["refused"]
    s.ask("PUT", PATH, 409, days=90, storage_class="STANDARD_IA")


def test_catalogs_that_do_it_themselves(shop):
    s = shop(catalog={"catalog_type": "s3tables", "warehouse": "arn:aws:s3tables:eu-central-1:123456789012:bucket/b"})
    assert "by itself" in s.ask("GET", PATH)["refused"]
