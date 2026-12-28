"""When a running query is over a limit, and what we say about it."""
from datetime import datetime, timezone

import pytest
from pydantic import ValidationError

from app.services.platform import cost_controls, cost_sources, cost_stages
from app.services.platform.cost_client import RunningQuery
from app.services.platform.cost_limits import Known, Limits, cost_so_far, over, spared, without_effect


def query(**more):
    return RunningQuery(**{"external_id": "q", "started_at": datetime.now(timezone.utc), "running_ms": 1_800_000,
                           "subject": "ana", "sql": "", "reads": True, "place": "W", **more})


@pytest.mark.parametrize("engine, q, known, sharing, usd", [
    ("snowflake", query(units_per_hour=8), Known({"usd_per_credit": 3}), 1, 12.0),
    ("snowflake", query(units_per_hour=8), Known({"usd_per_credit": 3}), 4, 3.0),
    ("snowflake", query(units_per_hour=None), Known({"usd_per_credit": 3}), 1, None),
    ("snowflake", query(units_per_hour=8), Known(), 1, None),
    ("databricks", query(), Known({"usd_per_dbu": 0.5}, {"W": 40.0}), 1, 10.0),
    ("databricks", query(), Known({"usd_per_dbu": 0.5}), 1, None),
    ("redshift", query(units_per_hour=4), Known({"usd_per_node_hour": 1.5}), 2, 1.5),
    ("redshift_serverless", query(units_per_hour=64), Known({"usd_per_rpu_hour": 0.375}), 1, 12.0),
    ("trino", query(bytes_scanned=2 * 10**12), Known({"usd_per_tb": 5}), 9, 10.0),
    ("trino", query(), Known({"usd_per_tb": 5}), 1, None),
    ("bigquery", query(bytes_scanned=2**40), Known({"usd_per_tb": 6.25}), 1, 6.25),
    ("bigquery", query(units=10.0, bytes_scanned=2**40), Known({"usd_per_tb": 6.25, "usd_per_slot_hour": 0.04}), 1, 0.4),
])
def test_cost_so_far(engine, q, known, sharing, usd):
    got = cost_so_far(engine, q, known, sharing)
    assert got == (None if usd is None else pytest.approx(usd))


@pytest.mark.parametrize("limits, usd, says", [
    ({"max_minutes": 30}, None, None),
    ({"max_minutes": 29}, None, "30.0 minutes"),
    ({"max_bytes": 999}, None, "1.0 KB"),
    ({"max_bytes": 1000}, None, None),
    ({"max_usd": 5}, None, None),  # an unknown cost never stops a query
    ({"max_usd": 5}, 5.01, "$5.01"),
    ({"daily_usd_per_user": 10}, 2.0, None),
    ({"daily_usd_per_user": 10}, 2.5, "$8.00 was used earlier today"),
])
def test_over(limits, usd, says):
    got = over(query(bytes_scanned=1000), Limits(**limits), usd, Known(spent_today={"ana": 8.0}))
    assert (got is None) if says is None else says in got


def test_a_budget_needs_a_name():
    assert over(query(subject=None), Limits(daily_usd_per_user=1), 0.5, Known()) is None


def test_spared():
    assert spared(query(), Limits()) is None
    assert "changes data" in spared(query(reads=False), Limits())
    assert spared(query(reads=False), Limits(include_writes=True)) is None
    assert "never stopped" in spared(query(subject="ana"), Limits(exempt_users=[" ANA "], include_writes=True))


@pytest.mark.parametrize("bad", [{"max_minutes": 0}, {"max_usd": -1}, {"max_hours": 1}, {"max_bytes": 0}])
def test_limits_refuse_nonsense(bad):
    with pytest.raises(ValidationError):
        Limits(**bad)


@pytest.mark.parametrize("engine, limits, known, places, notes", [
    ("snowflake", {"max_minutes": 1}, Known(), [], 0),
    ("snowflake", {"max_usd": 1}, Known(), [], 1),
    ("snowflake", {"max_usd": 1}, Known({"usd_per_credit": 2}), [], 0),
    ("redshift", {"max_usd": 1}, Known(), [], 1),
    ("redshift_serverless", {"max_usd": 1}, Known({"usd_per_rpu_hour": 1}), [], 1),
    ("databricks", {"max_usd": 1}, Known({"usd_per_dbu": 2}), ["W"], 1),
    ("databricks", {"max_usd": 1}, Known({"usd_per_dbu": 2}, {"W": 3.0}), ["W"], 0),
    ("bigquery", {"max_usd": 1, "max_bytes": 5}, Known({"usd_per_slot_hour": 2}), [], 1),
])
def test_limits_that_cannot_work_are_named(engine, limits, known, places, notes):
    assert len(without_effect(engine, Limits(**limits), known, places)) == notes


@pytest.mark.parametrize("engine", cost_sources.ENGINES)
def test_every_engine_says_what_is_stopped_and_when(engine):
    found = cost_stages.of(engine)
    assert list(found) == ["before", "during", "after"] and found["during"] and found["after"]
    # Past the gateway we stop nothing before it runs. Only the warehouse can.
    assert all(s["by"] == "warehouse" for s in found["before"])


@pytest.mark.parametrize("engine", cost_sources.ENGINES)
def test_every_engine_has_controls(engine):
    found = cost_controls.controls(engine, {"role": 'a"b', "project": "p"}, Limits(max_minutes=1, max_bytes=5 * 10**9), ['W"; DROP'])
    assert found and all(c["command"] and c["effect"] and c["who"] for c in found)
    text = "\n".join(c["command"] for c in found)
    assert {"snowflake": "SET STATEMENT_TIMEOUT_IN_SECONDS = 60;", "databricks": "STATEMENT_TIMEOUT 60",
            "bigquery": "--maximum_bytes_billed=5000000000", "trino": "query.max-execution-time=60s",
            "redshift": '"value": 4768}', "redshift_serverless": "--breach-action deactivate"}[engine] in text
    if engine == "snowflake":
        assert '"W""; DROP"' in text and 'ROLE "a""b"' in text
    if engine == "bigquery":
        assert "= 300000" in text  # BigQuery takes no less than five minutes


@pytest.mark.parametrize("limits, said", [
    (Limits(max_bytes=1), True), (Limits(max_usd=1), True), (Limits(daily_usd_per_user=1), True), (Limits(max_minutes=1), False)])
def test_trino_may_not_count_the_data(limits, said):
    notes = without_effect("trino", limits, Known({"usd_per_tb": 5}), [])
    assert [n.startswith("Trino counts the bytes read only") for n in notes] == [True] * said
