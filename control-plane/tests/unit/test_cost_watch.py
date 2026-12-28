"""The guard, scheduled imports, budgets and exports of the cost module, on a real Postgres."""
import csv
import io
import json
import threading
import uuid
from datetime import date, datetime, timedelta, timezone

import pytest

from app.models.cost_watch import CostLogin, CostTeam
from app.models.platform import CostSpend, Policy, QueryDecision
from app.services.platform import cost_alerts, cost_focus, cost_guard, cost_idle, cost_imports, cost_teams, evidence
from app.services.platform.cost_client import OwnLimit, PastQuery, Place, PlaceHour, RunningQuery, SourceError

from cost_db import FakeWarehouse, needs_db, world  # noqa: F401 - world is a fixture

pytestmark = needs_db
NOW = datetime.now(timezone.utc)


def run(minutes, external_id="q1", **more):
    return RunningQuery(**{"external_id": external_id, "started_at": NOW, "running_ms": int(minutes * 60_000), "subject": "ana",
                           "sql": "select secret", "reads": True, "place": "BI", **more})


def guard(w, mode="enforce", limits=None, engine="snowflake", **more):
    key = w.login(engine)
    got = w.http.put(f"/cost/logins/{key}", json={"guard_mode": mode, "guard_limits": limits or {"max_minutes": 5}, **more})
    assert got.status_code == 200, got.text
    return key


def look(w, key, ago=0):
    w.db.rollback()
    w.db.query(CostLogin).filter(CostLogin.destination_id == key).update({"look_at": None})
    if ago:
        w.db.execute(cost_guard.CostStop.__table__.update().values(asked_at=datetime.now(timezone.utc) - timedelta(seconds=ago)))
    w.db.commit()
    cost_guard.turn(key)
    return w.all("SELECT external_id, state, reason, error, sql_shape FROM cost_stops ORDER BY external_id")


# ── Guard ───────────────────────────────────────────────────────────────────
def test_stops_only_what_is_over(world):
    world.module()
    key = guard(world)
    FakeWarehouse.queries = [run(6), run(4, "q2"), run(60, "load", reads=False)]
    rows = look(world, key)
    assert [k[0] for k in FakeWarehouse.killed] == ["q1"] and "limit is 5 minutes" in FakeWarehouse.killed[0][1]
    assert [(r.external_id, r.state) for r in rows] == [("load", "over"), ("q1", "asked")]
    assert "not stopped" in rows[0].reason and rows[1].sql_shape == "select ?"
    assert [(r.external_id, r.state) for r in look(world, key)] == [("load", "over"), ("q1", "stopped")]
    assert [a.alert_type for a in world.alerts()] == ["cost_query_stopped"]
    kinds = [e.kind for e in world.evidence()]
    assert kinds == ["cost_login_change", "cost_query_stop", "cost_query_over_limit", "cost_query_stopped"]
    assert not any("secret" in e.body or "ana" in e.body for e in world.evidence())


def test_watch_never_stops(world):
    world.module()
    key = guard(world, "watch")
    FakeWarehouse.queries = [run(6)]
    assert look(world, key)[0].state == "over" and FakeWarehouse.killed == [] and world.alerts() == []
    FakeWarehouse.queries = []
    assert look(world, key)[0].state == "ended"


def test_enforcing_later_stops_what_was_watched(world):
    world.module()
    key = guard(world, "watch")
    FakeWarehouse.queries = [run(6)]
    look(world, key)
    world.http.put(f"/cost/logins/{key}", json={"guard_mode": "enforce", "guard_limits": {"max_minutes": 5}})
    assert look(world, key)[0].state == "asked" and len(FakeWarehouse.killed) == 1


def test_a_query_that_does_not_stop_is_loud(world):
    world.module()
    key = guard(world)
    FakeWarehouse.obeys, FakeWarehouse.queries = False, [run(6)]
    assert look(world, key)[0].state == "asked"
    assert look(world, key)[0].state == "asked"  # it gets a minute to stop
    row = look(world, key, ago=61)[0]
    assert row.state == "not_stopped" and "still ran" in row.error
    assert ("cost_query_not_stopped", "error") in [(a.alert_type, a.severity) for a in world.alerts()]
    assert len(FakeWarehouse.killed) == 1
    FakeWarehouse.queries = []
    assert look(world, key)[0].state == "ended"


@pytest.mark.parametrize("retry, state", [(True, "over"), (False, "not_stopped")])
def test_a_refused_stop(world, retry, state):
    world.module()
    key = guard(world)
    FakeWarehouse.queries, FakeWarehouse.cancel_error = [run(6)], SourceError("no right", retry=retry)
    row = look(world, key)[0]
    assert (row.state, row.error) == (state, "no right")
    FakeWarehouse.cancel_error = None
    assert look(world, key)[0].state == ("asked" if retry else "not_stopped")


def test_blind_guard_raises_one_alert_and_recovers(world):
    world.module()
    key = guard(world)
    FakeWarehouse.error = SourceError("The warehouse did not answer (ConnectTimeout)")
    look(world, key)
    assert world.alerts() == []  # one failed look is not yet a problem
    world.db.query(CostLogin).update({"look_failed_since": NOW - timedelta(minutes=6)})
    world.db.commit()
    look(world, key), look(world, key)
    assert [a.alert_type for a in world.alerts()] == ["cost_guard_blind"]
    assert "did not answer" in world.http.get("/cost/logins").json()[0]["look_error"]
    FakeWarehouse.error = None
    look(world, key)
    assert world.alerts() == [] and world.http.get("/cost/logins").json()[0]["look_error"] is None


def test_an_unexpected_error_hides_its_text(world):
    world.module()
    key = guard(world)
    FakeWarehouse.error = ValueError("select secret")
    look(world, key)
    assert world.http.get("/cost/logins").json()[0]["look_error"] == "The look failed (ValueError)"


def test_two_copies_take_turns(world):
    world.module()
    key = guard(world)
    FakeWarehouse.obeys, FakeWarehouse.queries = False, [run(6)]
    threads = [threading.Thread(target=cost_guard.turn, args=(key,)) for _ in range(6)]
    [t.start() for t in threads], [t.join() for t in threads]
    assert len(FakeWarehouse.killed) == 1


def test_money_limits(world):
    world.module({"snowflake": {"usd_per_credit": 3}})
    key = guard(world, limits={"daily_usd_per_user": 10})
    world.ran(9.0)
    world.ran(100.0, days_ago=1)
    FakeWarehouse.queries = [run(30, units_per_hour=1), run(30, "q2", units_per_hour=1, subject="bob", place="OTHER")]
    rows = look(world, key)  # 1.50 so far for each
    assert [k[0] for k in FakeWarehouse.killed] == ["q1"] and "$9.00 was used earlier today" in rows[0].reason


def test_only_switched_on_logins_are_due(world):
    key = guard_off = world.login()
    world.module()
    assert cost_guard.due() == []
    world.http.put(f"/cost/logins/{key}", json={"guard_mode": "watch", "guard_limits": {"max_usd": 1}})
    assert cost_guard.due() == [key]
    world.db.execute(cost_guard.ModuleSetting.__table__.update().values(enabled=False))
    world.db.commit()
    assert cost_guard.due() == [] and guard_off


def test_switching_off_leaves_nothing_open(world):
    world.module()
    key = guard(world)
    FakeWarehouse.obeys, FakeWarehouse.queries = False, [run(6), run(9, "load", reads=False)]
    look(world, key)
    world.http.put(f"/cost/logins/{key}", json={"guard_mode": "off"})
    assert [r.state for r in world.all("SELECT state FROM cost_stops ORDER BY external_id")] == ["ended", "not_stopped"]


# ── Routes of the logins ────────────────────────────────────────────────────
def test_login_settings(world, monkeypatch):
    world.module()
    world.login("bigquery", connect={"kind": "bigquery"})  # data is written there; it is not ours to watch
    key = world.login(warehouse="WH", role="R", password_encrypted="gAAAA")
    assert [r["destination_id"] for r in world.http.get("/cost/logins").json()] == [str(key)]
    assert world.http.put(f"/cost/logins/{key}", json={"guard_mode": "watch"}).status_code == 422
    assert world.http.put(f"/cost/logins/{key}", json={"guard_limits": {"nonsense": 1}}).status_code == 422
    assert world.http.put(f"/cost/logins/{key}", json={"import_every_minutes": 1}).status_code == 422
    assert world.http.put(f"/cost/logins/{uuid.uuid4()}", json={}).status_code == 404
    got = world.http.put(f"/cost/logins/{key}", json={"guard_mode": "watch", "guard_limits": {"max_usd": 1, "exempt_users": ["ana"]}}).json()
    assert got["guard_limits"]["exempt_users"] == ["ana"] and "price per credit" in got["notes"][0]
    assert "ana" not in world.evidence()[0].body
    shown = world.http.get(f"/cost/logins/{key}/controls")
    assert any('ALTER WAREHOUSE "WH" SET STATEMENT_TIMEOUT' in c["command"] for c in shown.json()["controls"]) and "gAAAA" not in shown.text
    assert shown.json()["stages"]["before"] and "never in the warehouse" in shown.json()["gateway"]
    monkeypatch.setattr(FakeWarehouse, "own_limits", lambda self: [OwnLimit("Longest time", None, "Not visible")])
    assert world.http.get(f"/cost/logins/{key}/own-limits").json() == [{"title": "Longest time", "on": None, "detail": "Not visible"}]

    def refuses(self):
        raise SourceError("The login may not do this", retry=False)
    monkeypatch.setattr(FakeWarehouse, "own_limits", refuses)
    assert world.http.get(f"/cost/logins/{key}/own-limits").status_code == 502


def test_another_customer_sees_nothing(world):
    mine, theirs = uuid.uuid4(), uuid.uuid4()
    world.module(bank_id=mine), world.module(bank_id=theirs)
    world.user.bank_id = mine
    key = world.login(bank_id=mine)
    assert world.http.put(f"/cost/logins/{key}", json={"guard_mode": "watch", "guard_limits": {"max_minutes": 1}}).status_code == 200
    FakeWarehouse.queries = [run(6)]
    look(world, key)
    team = world.http.post("/cost/teams", json={"name": "BI", "members": ["ana"]}).json()["cost_team_id"]
    assert len(world.http.get("/cost/stops").json()) == 1
    world.user.bank_id = theirs
    for path in ("logins", "stops", "teams", "idle", "engines", "refusals"):
        assert world.http.get(f"/cost/{path}").json() == [], path
    assert world.http.put(f"/cost/logins/{key}", json={}).status_code == 404
    assert world.http.get(f"/cost/logins/{key}/controls").status_code == 404
    assert world.http.get(f"/cost/logins/{key}/own-limits").status_code == 404
    assert world.http.delete(f"/cost/teams/{team}").status_code == 404


# ── Scheduled imports ───────────────────────────────────────────────────────
def past(external_id="p1", **more):
    return PastQuery(**{"external_id": external_id, "started_at": NOW - timedelta(hours=1), "subject": "ana", "sql": "select 1",
                        "duration_ms": 5, "bytes_scanned": 10, "units": 2.0, "failed": False, "role": "analyst", "tag": "bi",
                        "place": "BI", **more})


def test_scheduled_import(world):
    world.module({"snowflake": {"usd_per_credit": 3}})
    key = world.login()
    world.http.put(f"/cost/logins/{key}", json={"import_every_minutes": 60})
    FakeWarehouse.past = [past()]
    FakeWarehouse.shown = [Place("BI", "BI", "Small", 600)]
    FakeWarehouse.by_hour = [PlaceHour("BI", NOW.replace(minute=0, second=0, microsecond=0), 4.0, 1.0)]
    cost_imports.queue_due(), cost_imports.queue_due()
    assert len(world.all("SELECT 1 FROM platform_jobs")) == 1
    assert cost_imports.run_next() and not cost_imports.run_next()
    assert (NOW - FakeWarehouse.asked_since).days in (29, 30)
    row = world.all("SELECT role_name, query_tag, place, cost_usd FROM warehouse_queries")[0]
    assert tuple(row) == ("analyst", "bi", "BI", 6.0)
    assert world.http.get("/cost/logins").json()[0]["imported_at"] is not None  # kept after the job ended
    idle = world.http.get("/cost/idle").json()[0]
    assert (idle["idle_usd"], idle["saving_usd"], idle["command"]) == (3.0, pytest.approx(2.7), 'ALTER WAREHOUSE "BI" SET AUTO_SUSPEND = 60;')
    world.db.query(CostLogin).update({"import_due_at": NOW - timedelta(minutes=1)})
    world.db.commit()
    cost_imports.queue_due()
    [job] = world.all("SELECT payload FROM platform_jobs WHERE finished_at IS NULL")
    assert job.payload["days"] in (2, 3)


@pytest.mark.parametrize("engine, wait, idle, share, says", [
    ("snowflake", 600, 5.0, 0.9, "10 minutes"), ("snowflake", 60, 5.0, 0, None), ("snowflake", 600, 0, 0, None),
    ("snowflake", None, None, 1, "never stops"), ("snowflake", 600, None, 0, None), ("databricks", 1200, 5.0, 0.5, "20 minutes"),
    ("databricks", 300, 5.0, 0, None)])
def test_idle_advice(engine, wait, idle, share, says):
    got = cost_idle._advice(engine, 'W"x', wait, idle)
    assert got["share"] == pytest.approx(share) and (got["advice"] is None if says is None else says in got["advice"])
    assert engine != "snowflake" or not says or got["command"] == 'ALTER WAREHOUSE "W""x" SET AUTO_SUSPEND = 60;'


def test_failing_and_missing_imports_are_loud(world):
    world.module()
    key = world.login()
    world.http.put(f"/cost/logins/{key}", json={"import_every_minutes": 60})
    FakeWarehouse.error = SourceError("The warehouse refused the login", retry=False)
    cost_imports.queue_due(), cost_imports.run_next()
    [alert] = world.alerts()
    assert alert.alert_type == "cost_import_missed" and "refused the login" in alert.message
    world.db.query(CostLogin).update({"imported_at": NOW - timedelta(hours=9), "import_due_at": NOW + timedelta(hours=1)})
    world.db.commit()
    cost_imports.queue_due()
    assert "out of date" in world.alerts()[0].title and len(world.alerts()) == 1
    FakeWarehouse.error = None
    world.http.post("/cost/imports", json={"engine": "snowflake", "destination_id": str(key), "days": 1})
    cost_imports.run_next()
    assert world.alerts() == []


def test_a_deleted_login_is_forgotten(world):
    world.module()
    key = guard(world, import_every_minutes=60)
    world.db.execute(cost_guard.Destination.__table__.update().values(is_deleted=True))
    world.db.commit()
    cost_imports.queue_due()
    assert world.all("SELECT 1 FROM cost_logins") == [] and key


def test_idle_time_that_cannot_be_read_is_said(world, monkeypatch):
    world.module()
    key = world.login()
    monkeypatch.setattr(FakeWarehouse, "places", lambda self: (_ for _ in ()).throw(SourceError("no right", retry=False)))
    world.http.post("/cost/imports", json={"engine": "snowflake", "destination_id": str(key), "days": 1})
    cost_imports.run_next()
    [job] = world.all("SELECT status, result FROM platform_jobs")
    assert job.status == "succeeded" and "no right" in job.result["idle_error"]


# ── Alerts ──────────────────────────────────────────────────────────────────
def test_an_alert_closed_by_a_person_stays_closed_until_the_problem_returns(world):
    def raised():
        cost_alerts.raise_alert(world.db, None, "k", kind="t", severity="warning", title="t", message="m")
        world.db.commit()

    raised(), raised()
    assert len(world.alerts()) == 1
    world.db.execute(cost_alerts.Alert.__table__.update().values(resolved=True, resolved_at=NOW))
    world.db.commit()
    raised()
    assert world.alerts() == []
    cost_alerts.close_alert(world.db, None, "k", "over")
    raised()
    assert len(world.alerts()) == 1


# ── Teams ───────────────────────────────────────────────────────────────────
def team(w, **more):
    got = w.http.post("/cost/teams", json={"name": "BI", "members": ["ana"], **more})
    assert got.status_code == 201, got.text
    return got.json()


@pytest.mark.parametrize("member, usd", [("ANA", 1), ("role:analyst", 2), ("tag:mark*", 4), ("warehouse:b_i", 8), ("*", 15), ("a%", 0),
                                         ("role:*", 2), ("nobody", 0)])
def test_who_belongs_to_a_team(world, member, usd):
    world.module()
    world.ran(1.0, subject="ana")
    world.ran(2.0, subject="x", role_name="analyst")
    world.ran(4.0, subject="x", query_tag="Marketing-1")
    world.ran(8.0, subject="x", place="B_I")
    assert team(world, members=[member])["today_usd"] == usd


def test_gateway_and_history_are_not_added_up(world):
    world.module()
    world.ran(3.0, engine="trino")
    for engine, usd in (("trino", 5.0), ("duckdb", 1.0)):
        world.db.add(CostSpend(day=NOW.date(), subject="ana", engine=engine, instance="a", usd=usd))
    world.db.add(CostSpend(day=NOW.date(), subject="rule:x", engine="trino", instance="a", usd=99))
    world.db.commit()
    assert team(world)["today_usd"] == 6.0
    assert team(world, name="all", members=["*"])["today_usd"] == 6.0


def test_team_alerts(world):
    world.module()
    for ago in range(1, 8):
        world.ran(2.0, days_ago=ago)
    world.ran(8.5)
    team(world, daily_usd=10, monthly_usd=10_000, jump_factor=3)
    cost_teams.check_all(), cost_teams.check_all()
    titles = sorted(a.title for a in world.alerts())
    assert titles == ["Team BI spends much more than usual", "Team BI used 85% of its daily budget"]
    world.ran(3.0)
    cost_teams.check_all()
    assert ("error", "Team BI used 115% of its daily budget") in [(a.severity, a.title) for a in world.alerts()]
    assert len(world.alerts()) == 2


def test_no_jump_without_enough_days(world):
    world.module()
    world.ran(1.0, days_ago=1), world.ran(50.0)
    assert team(world, jump_factor=2)["usual_day_usd"] is None
    cost_teams.check_all()
    assert world.alerts() == []


def test_shared_rule_budget_warns_before_it_refuses(world):
    world.module()
    rule = Policy(module="cost", name="agents", scope={}, mode="enforce", rule={"daily_usd_budget": 10, "budget_shared": True})
    world.db.add(rule)
    world.db.commit()
    world.db.add(CostSpend(day=NOW.date(), subject=f"rule:{rule.policy_id}", engine="trino", instance="a", usd=8.1))
    world.db.commit()
    cost_teams.check_all()
    assert "81% used" in world.alerts()[0].title


def test_team_input(world):
    world.module()
    team(world)
    for bad in ({"members": []}, {"members": ["role:"]}, {"daily_usd": 0}, {"warn_percent": 101}):
        assert world.http.post("/cost/teams", json={"name": "X", "members": ["a"], **bad}).status_code == 422, bad
    assert world.http.post("/cost/teams", json={"name": "bi", "members": ["a"]}).status_code == 409
    key = world.http.get("/cost/teams").json()[0]["cost_team_id"]
    assert world.http.put(f"/cost/teams/{key}", json={"name": "BI", "members": ["b", "b "]}).json()["members"] == ["b"]
    assert world.http.delete(f"/cost/teams/{key}").status_code == 204 and world.db.query(CostTeam).count() == 0


# ── Suggestions, reasons, export ────────────────────────────────────────────
def reads(name="lake.t", size=10**9, known=True):
    return [{"table": name, "known": known, "sure": True, "bytes": size}]


def test_cheaper_engine(world):
    world.module({"duckdb": {"usd_per_tb": 0}, "trino": {"usd_per_tb": 1}})
    for shape, tables in (("select a from lake.t", reads()), ("select b from lake.big", reads("lake.big", 10**12)),
                          ("select c from other", reads("other", known=False)), ("insert into lake.t select 1", reads()),
                          ("select 1", [])):
        world.ran(5.0, sql_shape=shape, fingerprint=shape, tables=tables, bytes_scanned=7)
    got = {r["fingerprint"]: r for r in world.http.get("/cost/engines").json()}
    assert {k: (v["suggested"], v["saving_usd"]) for k, v in got.items()} == {
        "select a from lake.t": ("duckdb", 5.0), "select b from lake.big": ("trino", 4.0)}


def test_reasons_of_refusals(world):
    world.module()
    rule = Policy(module="cost", name="cap", scope={}, rule={}, mode="enforce")
    other = Policy(module="access", name="no", scope={}, rule={}, mode="enforce")
    world.db.add_all([rule, other])
    world.db.flush()
    for r in (rule, other):
        evidence.append(world.db, bank_id=None, actor="service:policyd", kind="query_decision", subject="agent:x",
                        body={"policy": str(r.policy_id), "reason": "Reads 2 TB. Filter on day.", "at": NOW.isoformat()})
    world.db.add(QueryDecision(minute=NOW, module="cost", policy_id=rule.policy_id, subject="agent:x", decision="deny", mode="enforce",
                               count=2, estimated_usd=10))
    world.db.commit()
    [row] = world.http.get("/cost/refusals").json()
    assert (row["policy_name"], row["reason"]) == ("cap", "Reads 2 TB. Filter on day.")
    assert world.http.get("/cost/summary").json()["blocked_estimated_usd"] == 10


def test_focus_export(world):
    world.module({"snowflake": {"usd_per_credit": 3}})
    first = date(2026, 11, 1)
    at = datetime(2026, 11, 30, 23, 59, tzinfo=timezone.utc)
    world.ran(0.000001, subject="=cmd()", started_at=at, units=2.0, place="BI", bytes_scanned=1)
    world.ran(None, started_at=at)
    world.ran(9.0, started_at=datetime(2026, 12, 1, tzinfo=timezone.utc))
    world.ran(6.25, engine="bigquery", started_at=at, bytes_billed=2**40, bytes_scanned=5)
    key = world.login()
    for engine, place in (("snowflake", "BI"), ("databricks", "abc")):
        world.db.add(cost_focus.CostPlaceHour(destination_id=key, engine=engine, place=place, hour=at.replace(minute=0), units=4, idle_units=1.5))
    world.db.commit()
    got = world.http.get("/cost/focus", params={"month": "2026-11"})
    assert got.headers["content-disposition"].endswith('focus-1.5-2026-11.csv"')
    rows = list(csv.DictReader(io.StringIO(got.text)))
    assert [(r["ServiceName"], r["x_EstimatedCost"], r["PricingQuantity"], r["PricingUnit"]) for r in rows] == [
        ("BigQuery", "6.25", "1", "TiB"), ("Snowflake Virtual Warehouses", "0.000001", "2", "Credits"),
        ("Snowflake Virtual Warehouses", "4.5", "1.5", "Credits")]
    assert rows[1]["x_UserName"] == "'=cmd()" and rows[1]["ChargePeriodEnd"] == rows[1]["BillingPeriodEnd"] == "2026-12-01T00:00:00Z"
    must = ("BilledCost BillingAccountId BillingCurrency BillingPeriodStart BillingPeriodEnd ChargeCategory ChargeDescription "
            "ChargePeriodStart ChargePeriodEnd ContractedCost EffectiveCost InvoiceIssuerName ListCost PricingQuantity PricingUnit "
            "ServiceCategory ServiceName ServiceProviderName").split()
    assert all(r[c] != "" for r in rows for c in must)
    assert {r["BilledCost"] for r in rows} == {r["EffectiveCost"] for r in rows} == {"0"}
    about = world.http.get("/cost/focus/metadata", params={"month": "2026-11"}).json()
    assert about["QueriesWithoutCost"] == 1 and json.dumps(about).count("x_EstimatedCost") >= 2 and first
    assert world.http.get("/cost/focus", params={"month": "2026-13"}).status_code == 422
