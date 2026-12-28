"""Scans for personal data that nobody has to start."""
from datetime import datetime, timedelta, timezone

import pytest

LAKE = {"catalog_type": "rest", "catalog_uri": "https://catalog.example.com", "warehouse": "s3://w", "s3_region": "eu-west-1"}


@pytest.fixture
def lake(world):
    world.module("access")
    source = world.system("source", "postgresql", {}, {("public", t): ["id", "mail"] for t in ("people", "orders")})
    world.connection = world.connect(source, world.system("destination", "iceberg", dict(LAKE)), "people", "orders").json()
    return world


def tick(world):
    from app.services.platform import access_schedule

    access_schedule._last.clear()
    access_schedule.tick()
    world.db.rollback()


def scans(world):
    return {t["table_ref"]: t for t in world.api.get("/access/scans").json()["tables"]}


def work(world, guesses=(), rows=10, ok=True):
    """What lakeops does with the next job, through the same routes."""
    import httpx

    base = str(world.api.base_url).split("/api/")[0]
    with httpx.Client(base_url=base + "/api/v1/internal", headers={"X-Worker-Token": "test-secret"}) as c:
        job = c.post("/platform/jobs/claim", json={"worker": "w", "kinds": ["scan_personal"], "lease_seconds": 60}).json()
        if job is None:
            return None
        if ok:
            out = c.post("/access/suggestions", json={"job_id": job["job_id"], "attempt": job["attempt"], "rows": rows, "complete": True, "guesses": [
                {"column": n, "tag": t, "kind": k, "confidence": 0.9 if t else 0, "values": rows, "hits": 1} for n, t, k in guesses]})
            assert out.status_code == 200, out.text
        out = c.post(f"/platform/jobs/{job['job_id']}/finish", json={"worker": "w", "attempt": job["attempt"], "ok": ok, "retry": False,
                                                          **({} if ok else {"error": "a data file could not be read"})})
        assert out.status_code == 200, out.text
        world.db.rollback()
        return job["table_ref"]


def alerts(world, kind):
    from app.models.system import Alert

    world.db.rollback()
    return world.db.query(Alert).filter(Alert.alert_type == kind, Alert.resolved.is_(False)).all()


def test_new_tables_are_scanned_once(lake):
    assert {r: t["state"] for r, t in scans(lake).items()} == {"lake.people": "never", "lake.orders": "never"}
    tick(lake)
    tick(lake)
    assert {t["state"] for t in scans(lake).values()} == {"waiting"}
    done = {work(lake, [("id", "none", None), ("mail", "personal", "email")]), work(lake, [("id", "none", None)])}
    assert done == {"lake.people", "lake.orders"} and work(lake) is None
    tick(lake)
    assert work(lake) is None and {t["state"] for t in scans(lake).values()} == {"done"}
    [alert] = alerts(lake, "personal_data_found")
    assert "mail" in alert.message and alert.severity == "warning" and "1 table" in alert.title
    ref = next(iter(alert.alert_context["tables"]))
    assert lake.api.put("/platform/tags", json={"table_ref": ref, "column_name": "mail", "tag": "personal"}).status_code == 200
    tick(lake)
    assert alerts(lake, "personal_data_found") == []


def test_severe_kinds_and_a_second_table_on_the_same_day(lake):
    tick(lake)
    work(lake, [("a", "personal", "email")])
    work(lake, [("b", "personal", "card")])
    [alert] = alerts(lake, "personal_data_found")
    assert alert.severity == "critical" and "2 tables" in alert.title


def test_a_new_column_is_scanned(lake):
    from app.models.platform import TableSchema

    tick(lake)
    while work(lake, [("id", "none", None), ("mail", "none", None)]):
        pass
    old = datetime.now(timezone.utc) - timedelta(minutes=1)
    lake.db.add(TableSchema(connection_id=lake.connection["connection_id"], source_schema="public", source_table="people", fingerprint="2",
                            columns=[{"name": "id"}, {"name": "mail"}, {"name": "Card"}], created_at=old))
    lake.db.commit()
    assert scans(lake)["lake.people"]["new_columns"] == ["card"]
    tick(lake)
    assert work(lake, [("id", "none", None), ("mail", "none", None), ("card", "personal", "card")]) == "lake.people"
    assert work(lake) is None and scans(lake)["lake.people"]["new_columns"] == []


def test_again_after_a_while_and_empty_tables_sooner(lake):
    from app.models.governance import PersonalScan

    tick(lake)
    first = work(lake, rows=0)
    second = work(lake, rows=5)
    for days, expected in ((2, {first}), (31, {first, second})):
        lake.db.query(PersonalScan).update({"scanned_at": datetime.now(timezone.utc) - timedelta(days=days)})
        lake.db.commit()
        tick(lake)
        assert {work(lake, rows=5), work(lake, rows=5)} - {None} == expected


def test_a_scan_that_fails_is_told(lake):
    tick(lake)
    failed = work(lake, ok=False)
    assert scans(lake)[failed]["state"] == "failed" and "data file" in scans(lake)[failed]["reason"]
    tick(lake)
    [alert] = alerts(lake, "personal_data_not_scanned")
    assert failed in alert.message and work(lake) != failed and work(lake) is None  # not again at once
    assert lake.api.post("/access/scans", json={"table_ref": failed}).status_code == 202
    assert work(lake) == failed
    tick(lake)
    assert alerts(lake, "personal_data_not_scanned") == []


def test_lakeops_that_does_not_run_is_told(lake):
    from app.models.platform import PlatformJob

    tick(lake)
    assert alerts(lake, "personal_data_not_scanned") == []
    lake.db.query(PlatformJob).update({"created_at": datetime.now(timezone.utc) - timedelta(hours=7)})
    lake.db.commit()
    tick(lake)
    [alert] = alerts(lake, "personal_data_not_scanned")
    assert "2 tables" in alert.title and "lakeops" in alert.message


def test_switched_off(lake):
    lake.module("access", scan_new=False)
    tick(lake)
    assert work(lake) is None and {t["due"] for t in scans(lake).values()} == {False}
    lake.module("access", scan_new="what")  # cannot be read: stays on
    tick(lake)
    assert work(lake)


def test_a_place_that_cannot_be_scanned_says_so(world):
    world.module("access")
    source = world.system("source", "postgresql", {}, {("public", "people"): ["id"]})
    assert world.connect(source, world.system("destination", "postgresql", {"host": "db.example.com"}), "people").status_code == 201
    tick(world)
    [table] = scans(world).values()
    assert table["state"] == "cannot" and "by hand" in table["reason"] and work(world) is None
