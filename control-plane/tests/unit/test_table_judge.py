"""Freshness, row drops and empty values, from measurements."""
from datetime import datetime, timedelta, timezone

import pytest

from app.services.table_watch import judge
from app.services.table_watch.judge import Sample, TimeColumn
from app.services.table_watch.sources import as_time

NOW = datetime(2026, 12, 25, 12, 0, tzinfo=timezone.utc)


def at(minutes):
    return NOW - timedelta(minutes=minutes)


@pytest.mark.parametrize("names, small, chosen", [
    ([("created_at", True), ("updated_at", True)], False, "updated_at"),
    ([("created_at", True), ("updated_at", False)], False, "created_at"),  # asking must not read a large table
    ([("created_at", False), ("updated_at", False)], True, "updated_at"),
    ([("due_date", True), ("birthday", True), ("expires_at", True), ("valid_until", True)], True, None),
    ([("LastModifiedDate", True)], False, "LastModifiedDate"),
    ([("createdAt", True)], False, "createdAt"),
    ([("gmt_modified", True)], False, "gmt_modified"),
    ([("update_time", True), ("insert_ts", True)], False, "update_time"),
    ([("updated_at", False)], False, None),
    ([], True, None),
])
def test_only_a_column_that_says_when_a_row_was_written_is_used(names, small, chosen):
    name, why_not = judge.choose([TimeColumn(*n) for n in names], small)
    assert name == chosen and bool(why_not) == (chosen is None)


def test_a_copy_is_behind_from_the_moment_we_saw_the_missing_row():
    # A table that was quiet for three days gets one row: seconds behind, not days.
    first = judge.freshness(at(1), at(3 * 1440), None, None, at(0))
    assert first == (at(1), at(0), None)
    later = NOW + timedelta(minutes=31)
    still = judge.freshness(NOW + timedelta(minutes=30), at(3 * 1440), first.awaited, first.behind_since, later)
    assert still.behind_since == at(0) and judge.is_behind(still.behind_since, 30, later)
    assert not judge.is_behind(still.behind_since, 60, later)


def test_a_busy_table_that_keeps_up_is_never_behind():
    state = judge.Freshness(None, None)
    for step in range(100):
        now = NOW + timedelta(minutes=5 * step)
        state = judge.freshness(now, now - timedelta(minutes=4), state.awaited, state.behind_since, now)
        assert not judge.is_behind(state.behind_since, 6, now)


def test_a_row_that_was_deleted_at_the_source_is_not_awaited_for_ever():
    assert judge.freshness(at(100), at(100), at(50), at(40), NOW) == (None, None, None)


def test_empty_tables_rounding_and_dates_in_the_future():
    assert judge.freshness(None, None, None, None, NOW) == (None, None, None)
    assert judge.freshness(at(1), at(1) - timedelta(milliseconds=900), None, None, NOW).behind_since is None
    assert judge.freshness(at(1), None, None, None, NOW).awaited == at(1)
    assert "future" in judge.freshness(datetime(9999, 12, 31, tzinfo=timezone.utc), at(1), None, None, NOW).problem


def test_the_copy_is_only_read_when_it_can_have_changed_the_answer():
    assert not judge.needs_copy(at(5), at(5), None)
    assert not judge.needs_copy(None, None, None)
    assert judge.needs_copy(at(5), at(6), None) and judge.needs_copy(at(5), None, None) and judge.needs_copy(at(5), at(5), at(7))


def test_lost_rows_are_seen_against_the_last_day():
    kept, before = [], None
    for hour, rows in enumerate((1000, 1010, 600)):
        kept, before = judge.count_rows(kept, rows, NOW + timedelta(hours=hour))
    assert before == 1010 and judge.lost_rows(before, 600, 30) and not judge.lost_rows(before, 600, 50)
    kept, before = judge.count_rows(kept, 600, NOW + timedelta(hours=27))
    assert before == 600  # a day later this is how large the table is
    assert not judge.lost_rows(99, 0, 30) and not judge.lost_rows(None, 0, 30)


def look(state, found, rows, share, hours, **more):
    return judge.emptier(state, found, Sample(rows, {"email": share, "id": 0.0}, str(hours)), 20, NOW + timedelta(hours=hours), **more)


def test_values_that_are_suddenly_empty():
    state, found = look({}, {}, 1000, 2, 0)
    assert found == {}
    state, found = look(state, found, 500, 3, 1)
    state, found = look(state, found, 200, 98, 2)
    assert found["email"]["now"] == 98 and found["email"]["before"] == pytest.approx(2.3)
    assert set(found) == {"email"}
    assert len(state["kept"]) == 2 and state["mark"] == "2"  # the bad rows do not become what is usual
    state, found = look(state, found, 10, 0, 3)
    assert found and state["mark"] == "2"  # ten rows prove nothing, and are read again with the next ones
    state, found = look(state, found, 300, 1, 4)
    assert found == {}


def test_after_three_days_the_new_share_is_the_normal_one():
    state, found = look({}, {}, 1000, 2, 0)
    state, found = look(state, found, 1000, 50, 1)
    assert found
    state, found = look(state, found, 1000, 50, 1 + 73)
    assert found == {} and len(state["kept"]) == 1
    assert look(state, found, 1000, 50, 80)[1] == {}


@pytest.mark.parametrize("text, expected", [
    ("2026-12-25 11:30:00.5", datetime(2026, 12, 25, 11, 30, 0, 500000, tzinfo=timezone.utc)),
    ("2026-12-25T11:30:00Z", datetime(2026, 12, 25, 11, 30, tzinfo=timezone.utc)),
    ("2026-12-25 13:30:00+02:00", datetime(2026, 12, 25, 11, 30, tzinfo=timezone.utc)),
    ("2026-12-25", datetime(2026, 12, 25, tzinfo=timezone.utc)), ("", None), (None, None)])
def test_times_of_all_databases_are_read_alike(text, expected):
    assert as_time(text) == expected
