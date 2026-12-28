"""What upkeep is due, which partitions are quiet, what to sort by and what waste costs."""
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace
from uuid import uuid4

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from app.schemas.platform import UpkeepSettings  # noqa: E402
from app.services.platform import upkeep_facts as facts, upkeep_retention as retention  # noqa: E402
from app.services.platform.upkeep_scheduler import _due  # noqa: E402

NOW = datetime(2026, 12, 25, 12, tzinfo=timezone.utc)
ALL = ("measure", "compact", "expire", "remove_orphans", "waste")


def stat(age=timedelta(minutes=1), **values):
    return SimpleNamespace(**{"measured_at": NOW - age, "snapshots": 1, "small_files": 0, "delete_files": 0, "snapshot_id": 7, **values})


def ran(ago, *kinds):
    return {k: NOW - ago for k in kinds or ALL}


def test_a_table_that_was_never_measured_is_measured_first():
    assert _due(UpkeepSettings(), None, {}, {}, NOW) == ["measure"]
    assert _due(UpkeepSettings(), None, ran(timedelta(minutes=5)), {}, NOW) == []


def test_versions_expire_daily_and_at_the_limit_every_quarter_of_an_hour():
    some = UpkeepSettings(max_snapshots=2000)
    recently, before = ran(timedelta(minutes=10)), ran(timedelta(minutes=16))
    assert _due(some, stat(snapshots=1500), before, {}, NOW) == []
    assert _due(some, stat(snapshots=2001), before, {}, NOW) == ["expire"]
    assert _due(some, stat(snapshots=2001), recently, {}, NOW) == []
    assert _due(some, stat(snapshots=30), {**before, "expire": NOW - timedelta(days=1)}, {}, NOW) == ["expire"]
    assert _due(UpkeepSettings(max_snapshots=0), stat(snapshots=90000), before, {}, NOW) == []
    # Half way to the limit it is measured more often, or the limit would be seen too late.
    assert _due(some, stat(timedelta(minutes=16), snapshots=1500), before, {}, NOW) == ["measure"]
    assert _due(some, stat(timedelta(minutes=16), snapshots=500), before, {}, NOW) == []


def test_nessie_is_cleaned_daily_although_it_shows_one_version():
    old = {**ran(timedelta(minutes=20)), "expire": NOW - timedelta(days=1)}
    assert _due(UpkeepSettings(), stat(snapshots=1), old, {}, NOW, catalog="nessie") == ["expire"]
    assert _due(UpkeepSettings(), stat(snapshots=1), old, {}, NOW, catalog="polaris") == []


def test_tables_without_a_rule_only_get_the_guard():
    before = ran(timedelta(hours=1))
    busy = stat(snapshots=10001, small_files=50)
    assert _due(None, busy, before, {}, NOW, guard=10000) == ["measure", "expire"] or _due(None, busy, before, {}, NOW, guard=10000) == ["expire"]
    assert _due(None, busy, before, {}, NOW, guard=0) == []
    assert _due(None, stat(timedelta(days=1), snapshots=3), ran(timedelta(days=1)), {}, NOW, guard=10000) == ["measure"]
    assert _due(None, stat(timedelta(days=1), snapshots=3), ran(timedelta(days=1)), {}, NOW) == []


def test_sorting_goes_on_until_it_is_done():
    some, before = UpkeepSettings(sort_by=["id"]), ran(timedelta(hours=2))
    done = {"snapshot_id": "7"}
    assert _due(some, stat(), before, done, NOW) == []
    assert _due(some, stat(), before, {**done, "more": True}, NOW) == ["compact"]
    assert _due(some, stat(), {**before, "compact": NOW - timedelta(days=1)}, {"snapshot_id": "6"}, NOW) == ["compact"]
    assert _due(UpkeepSettings(), stat(), {**before, "compact": NOW - timedelta(days=1)}, {"snapshot_id": "6"}, NOW) == []


def test_quiet_time():
    positions, seq = [], 0
    for hour in range(60):
        for minute in (0, 30):
            seq += 1
            positions = facts.next_positions(positions, seq, NOW + timedelta(hours=hour, minutes=minute))
    end = NOW + timedelta(hours=59, minutes=30)
    assert len(positions) <= 26
    assert 68 <= facts.cold_before(positions, end) <= 72  # a day has 48 of them
    assert facts.cold_before(positions[-3:], end) == 0  # not known for a day yet
    assert facts.next_positions(positions, 5, end)[-1][1] == 5 and len(facts.next_positions(positions, 5, end)) == 1  # made anew


COLUMNS = [{"name": n, "sortable": n != "note", "time": n == "made_at"} for n in ("id", "customer_id", "made_at", "note", "day")]


def test_order_from_queries():
    shapes = ["select * from s.t where customer_id = ? and note like ? group by id"] * 6 + \
             ['SELECT x FROM s.t WHERE "MADE_AT" between ? and ? ORDER BY id'] * 4 + ["select count(*) from s.t"] * 20
    got = facts.propose(shapes, COLUMNS, ["day"], ["id"])
    assert got["columns"] == ["customer_id", "made_at"] and "10 recorded queries" in got["reason"]
    assert facts.propose(shapes[:2], COLUMNS, [], ["id"])["columns"] == ["id"]
    assert facts.propose([], COLUMNS, ["id"], ["id"]) is None
    assert facts.filtered_columns("select a from t where t.b in (?, ?) and c >= ? limit 5") == {"b", "c"}


def test_waste_has_no_invented_numbers():
    seen = SimpleNamespace(waste_at=NOW, waste={"current_bytes": 10 * 10**9, "old_bytes": 5 * 10**9, "old_files": 3, "unused_bytes": 10**9,
                                                "unused_files": 2, "small_bytes": 4 * 10**9, "waiting_bytes": 0, "other_bytes": 0})
    assert facts.waste(None, None, facts.read_options({})) is None
    free = facts.waste(seen, None, facts.read_options({}))
    assert free["old_versions"] == {"bytes": 5 * 10**9, "files": 3, "cost_month": None}
    assert free["small_files"]["bytes"] is None
    paid = facts.waste(seen, 0.25, facts.read_options({"price_per_gb_month": 0.02, "currency": "EUR"}))
    assert paid["old_versions"]["cost_month"] == 0.1 and paid["currency"] == "EUR"
    assert paid["small_files"] == {"bytes": 10**9, "files": None, "cost_month": 0.02}


def test_options_that_make_no_sense_count_as_not_set():
    for bad in (-1, 0, "0.02", True, None):
        assert facts.read_options({"price_per_gb_month": bad})["price_per_gb_month"] is None
    assert facts.read_options({"guard_snapshots": 0})["guard_snapshots"] == 0
    assert facts.read_options({"guard_snapshots": 5})["guard_snapshots"] == facts.DEFAULT_GUARD
    assert facts.read_options({"currency": "<b>"})["currency"] == "USD"


def test_an_approval_ends_with_every_change():
    here, days = uuid4(), 30
    row = SimpleNamespace(time_column="made_at", approved_at=NOW, approved_days=30, approved_destination_id=here,
                          preview={"days": 30, "time_column": "made_at", "destination_id": str(here)}, preview_at=NOW)
    assert retention.approved(row, days, here) and retention.preview_fits(row, days, here, NOW)
    assert not retention.approved(row, 29, here) and not retention.approved(row, None, here) and not retention.approved(row, days, uuid4())
    assert not retention.approved(SimpleNamespace(**{**vars(row), "time_column": None}), days, here)
    assert not retention.preview_fits(row, 29, here, NOW) and not retention.preview_fits(row, days, uuid4(), NOW)
    assert not retention.preview_fits(row, days, here, NOW + timedelta(days=7))
    assert retention.before(30, NOW) == datetime(2026, 11, 25, tzinfo=timezone.utc)
