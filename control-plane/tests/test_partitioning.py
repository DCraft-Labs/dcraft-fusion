"""v1.2.26 Task 1 tests: PK-range partitioning for multi-pod intra-table
parallelism. Covers the pure helpers in ``app.services.partitioning`` —
``naive_numeric_ranges`` and ``ranges_from_splits`` — which the producer
(``connections._enqueue_initial_load_tasks``) uses to split a table's PK
space into K disjoint sub-ranges before enqueuing K independent tasks.

The DB-touching ``partition_pk_ranges`` / ``_partition_mysql`` / ``_partition_pg``
paths are exercised by the integration suite; here we cover the math that
decides correctness (no gaps, no overlaps, full coverage, K ranges).

v1.2.27 P0 fix tests (added below): non-blocking partitioning — no ``COUNT(*)``,
``information_schema`` count, timeout + KILL + plan B fallback, no-PK-index
K=1, async 202 endpoint.
"""
import os
import sys


# Make ``app`` importable when run from the control-plane dir.
HERE = os.path.dirname(__file__)
CP_ROOT = os.path.abspath(os.path.join(HERE, ".."))
if CP_ROOT not in sys.path:
    sys.path.insert(0, CP_ROOT)

from app.services.partitioning import (  # noqa: E402
    DEFAULT_PARALLELISM,
    MAX_PARALLELISM,
    clamp_parallelism,
    naive_numeric_ranges,
    partition_pk_ranges,
    ranges_from_splits,
)


class TestClampParallelism:
    def test_none_falls_back_to_default(self):
        assert clamp_parallelism(None) == DEFAULT_PARALLELISM

    def test_non_numeric_falls_back_to_default(self):
        assert clamp_parallelism("abc") == DEFAULT_PARALLELISM

    def test_clamps_to_max(self):
        assert clamp_parallelism(1000) == MAX_PARALLELISM

    def test_clamps_to_min(self):
        assert clamp_parallelism(0) == 1
        assert clamp_parallelism(-3) == 1

    def test_passes_through_valid(self):
        assert clamp_parallelism(4) == 4
        assert clamp_parallelism("8") == 8
        assert clamp_parallelism(MAX_PARALLELISM) == MAX_PARALLELISM


class TestNaiveNumericRanges:
    def test_k_one_returns_single_unbounded(self):
        assert naive_numeric_ranges(0, 1000, 1) == [(None, None)]

    def test_none_bounds_return_single_unbounded(self):
        assert naive_numeric_ranges(None, 100, 4) == [(None, None)]
        assert naive_numeric_ranges(0, None, 4) == [(None, None)]

    def test_k_ranges_returned(self):
        ranges = naive_numeric_ranges(0, 1000, 4)
        assert len(ranges) == 4

    def test_first_start_open_last_end_open(self):
        ranges = naive_numeric_ranges(0, 1000, 4)
        assert ranges[0][0] is None
        assert ranges[-1][1] is None

    def test_interior_bounds_form_disjoint_cover(self):
        """The K ranges must be disjoint and cover [mn, mx] with no gaps or
        overlaps — this is the correctness invariant for multi-pod intra-table
        parallelism (no row is fetched by two pods, no row is skipped)."""
        mn, mx, k = 0, 1000, 4
        ranges = naive_numeric_ranges(mn, mx, k)
        for i in range(len(ranges) - 1):
            assert ranges[i][1] == ranges[i + 1][0], (
                f"gap/overlap between range {i} and {i+1}: {ranges}"
            )

    def test_monotonic_bounds(self):
        ranges = naive_numeric_ranges(0, 1000, 5)
        bounds = [r[1] for r in ranges[:-1]]
        assert bounds == sorted(bounds), f"interior bounds not monotonic: {bounds}"

    def test_equal_min_max_returns_single(self):
        assert naive_numeric_ranges(5, 5, 4) == [(None, None)]


class TestRangesFromSplits:
    def test_no_splits_returns_single_unbounded(self):
        assert ranges_from_splits(0, 1000, []) == [(None, None)]

    def test_none_bounds_return_single_unbounded(self):
        assert ranges_from_splits(None, 1000, [500]) == [(None, None)]
        assert ranges_from_splits(0, None, [500]) == [(None, None)]

    def test_k_minus_one_splits_yield_k_ranges(self):
        splits = [250, 500, 750]
        ranges = ranges_from_splits(0, 1000, splits)
        assert len(ranges) == 4

    def test_first_open_last_open(self):
        ranges = ranges_from_splits(0, 1000, [250, 500, 750])
        assert ranges[0][0] is None
        assert ranges[-1][1] is None

    def test_disjoint_cover(self):
        splits = [250, 500, 750]
        ranges = ranges_from_splits(0, 1000, splits)
        for i in range(len(ranges) - 1):
            assert ranges[i][1] == ranges[i + 1][0], (
                f"gap/overlap between range {i} and {i+1}: {ranges}"
            )

    def test_splits_used_as_boundaries(self):
        splits = [250, 500, 750]
        ranges = ranges_from_splits(0, 1000, splits)
        assert ranges[0] == (None, 250)
        assert ranges[1] == (250, 500)
        assert ranges[2] == (500, 750)
        assert ranges[3] == (750, None)


# ===========================================================================
# v1.2.27 P0 fix tests — non-blocking partitioning
# ===========================================================================

import asyncio  # noqa: E402
from types import SimpleNamespace  # noqa: E402
from unittest.mock import patch  # noqa: E402

import pytest  # noqa: E402

from app.services import partitioning as part_mod  # noqa: E402

pytestmark = pytest.mark.usefixtures("made_up_servers")


class FakeCursor:
    """Minimal cursor: records executed SQL + params, returns scripted rows
    from ``fetchone`` based on substring match, raises on configured
    substrings (to simulate timeouts), and asserts on forbidden substrings
    (e.g. ``COUNT(*)``)."""

    def __init__(self, scripts=None, raise_on=None, forbid=None):
        self.scripts = scripts or {}      # substring -> row
        self.raise_on = raise_on or {}    # substring -> Exception
        self.forbid = forbid or []        # list of substrings
        self.executed: list[tuple] = []

    def execute(self, sql, params=None):
        self.executed.append((sql, params))
        for needle in self.forbid:
            assert needle not in sql, f"forbidden SQL executed: {sql!r}"
        for needle, exc in self.raise_on.items():
            if needle in sql:
                raise exc
        return None

    def fetchone(self):
        for sql, _ in reversed(self.executed):
            for needle, row in self.scripts.items():
                if needle in sql:
                    return row
        return None

    def fetchall(self):
        r = self.fetchone()
        return [r] if r is not None else []

    def close(self):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


class FakeConn:
    """Context-manager connection yielding a FakeCursor."""

    def connect(self, sock=None):
        pass  # the address was looked up and opened before

    def __init__(self, cursor):
        self._cursor = cursor
        self.autocommit = True

    def cursor(self, **kw):
        return self._cursor

    def close(self):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


def _mysql_source():
    return {
        "host": "db.test", "port": 3306, "database_name": "dw",
        "username": "u", "password": "p",
    }


class TestNoCountStar:
    """Task 2: ``COUNT(*)`` is NEVER executed against the source."""

    def test_mysql_min_max_uses_information_schema_not_count(self):
        # PK index present, MIN/MAX returns 1..100, information_schema count.
        cur = FakeCursor(
            scripts={
                "information_schema.statistics": (1,),       # PK index exists
                "SELECT CONNECTION_ID()": (42,),
                "MIN(`id`), MAX(`id`)": (1, 100),
                "information_schema.tables": (1_000_000,),
            },
            forbid=["COUNT(*)"],
        )
        conn = FakeConn(cur)
        with patch("pymysql.connect", return_value=conn):
            ranges = partition_pk_ranges(_mysql_source(), "dw", "t", "id", "mysql", 4)
        assert len(ranges) == 4
        assert ranges[0][0] is None and ranges[-1][1] is None
        # No COUNT(*) in any executed query.
        for sql, _ in cur.executed:
            assert "COUNT(*)" not in sql, f"COUNT(*) executed: {sql!r}"

    def test_pg_min_max_uses_pg_class_not_count(self):
        # Postgres: pg_indexes says PK exists, MIN/MAX returns 1..100,
        # pg_class.reltuples returns 1_000_000.
        cur = FakeCursor(
            scripts={
                "pg_indexes": ({"?column?": 1},),
                "pg_backend_pid": ({"pid": 99},),
                "MIN(\"id\"), MAX(\"id\")": ({"min": 1, "max": 100}),
                "reltuples": ({"reltuples": 1_000_000},),
            },
            forbid=["COUNT(*)"],
        )
        conn = FakeConn(cur)
        with patch("psycopg2.connect", return_value=conn), \
             patch("psycopg2.extras", create=True):
            ranges = partition_pk_ranges(
                {**_mysql_source(), "port": 5432}, "dw", "t", "id", "postgres", 4
            )
        assert len(ranges) == 4
        for sql, _ in cur.executed:
            assert "COUNT(*)" not in sql


class TestProducesKDisjointRanges:
    """Task 7 test 1: mocked source returns MIN=1, MAX=100, table_rows=1_000_000
    -> K=4 disjoint ranges covering [1, 100]."""

    def test_mysql_produces_k_disjoint_ranges(self):
        cur = FakeCursor(
            scripts={
                "information_schema.statistics": (1,),
                "SELECT CONNECTION_ID()": (42,),
                "MIN(`id`), MAX(`id`)": (1, 100),
                "information_schema.tables": (1_000_000,),
            },
            forbid=["COUNT(*)"],
        )
        conn = FakeConn(cur)
        with patch("pymysql.connect", return_value=conn):
            ranges = partition_pk_ranges(_mysql_source(), "dw", "t", "id", "mysql", 4)
        assert len(ranges) == 4
        # Disjoint cover invariant.
        for i in range(len(ranges) - 1):
            assert ranges[i][1] == ranges[i + 1][0]
        assert ranges[0][0] is None and ranges[-1][1] is None


class TestTimeoutFallback:
    """Task 7 test 3: MIN/MAX raises a timeout -> falls back to plan B
    (first/last PK via ORDER BY LIMIT 1 + information_schema count)."""

    def test_mysql_timeout_falls_back_to_plan_b(self):
        # MIN/MAX raises (simulated server-side timeout). Plan B's
        # ORDER BY ... LIMIT 1 returns first=1, last=100.
        cur = FakeCursor(
            scripts={
                "information_schema.statistics": (1,),
                "SELECT CONNECTION_ID()": (42,),
                "ORDER BY `id` ASC LIMIT 1": (1,),
                "ORDER BY `id` DESC LIMIT 1": (100,),
                "information_schema.tables": (1_000_000,),
            },
            raise_on={"MIN(`id`), MAX(`id`)": RuntimeError("server timeout")},
            forbid=["COUNT(*)"],
        )
        conn = FakeConn(cur)
        with patch("pymysql.connect", return_value=conn):
            ranges = partition_pk_ranges(_mysql_source(), "dw", "t", "id", "mysql", 4)
        assert len(ranges) == 4
        assert ranges[0][0] is None and ranges[-1][1] is None


class TestKillCalledOnTimeout:
    """Task 7 test 4: KILL is called on the source when the query times out."""

    def test_mysql_kill_called_on_timeout(self):
        cur = FakeCursor(
            scripts={
                "information_schema.statistics": (1,),
                "SELECT CONNECTION_ID()": (42,),
                "ORDER BY `id` ASC LIMIT 1": (1,),
                "ORDER BY `id` DESC LIMIT 1": (100,),
                "information_schema.tables": (1_000_000,),
            },
            raise_on={"MIN(`id`), MAX(`id`)": RuntimeError("server timeout")},
            forbid=["COUNT(*)"],
        )
        conn = FakeConn(cur)
        kill_calls: list = []

        def fake_kill(host, port, database, user, password, conn_id):
            kill_calls.append(conn_id)

        with patch("pymysql.connect", return_value=conn), \
             patch.object(part_mod, "_mysql_kill", side_effect=fake_kill):
            partition_pk_ranges(_mysql_source(), "dw", "t", "id", "mysql", 4)
        # KILL was called with our connection id (42).
        assert 42 in kill_calls, f"KILL not called with conn_id=42; got {kill_calls}"


class TestNoPkIndexFallsBackToK1:
    """Task 7 test 5: no PK index -> K=1 with a warning (single range)."""

    def test_mysql_no_pk_index_returns_single_range(self):
        # information_schema.statistics returns None (no PK index row).
        cur = FakeCursor(
            scripts={"information_schema.statistics": None},
            forbid=["COUNT(*)", "MIN(`id`), MAX(`id`)"],
        )
        conn = FakeConn(cur)
        with patch("pymysql.connect", return_value=conn):
            ranges = partition_pk_ranges(_mysql_source(), "dw", "t", "id", "mysql", 4)
        assert ranges == [(None, None)]
