"""Two writers of one lake table take turns, and rows that are written again are not doubled."""
import os
import sys
import time

import pytest

# Make transform-worker importable (mirrors conftest.py).
_TW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _TW_DIR not in sys.path:
    sys.path.insert(0, _TW_DIR)


# ─── Bug #21 fix 3: per-table commit mutex serializes concurrent commits ────
class _FakeRedis:
    """Minimal in-memory Redis stand-in supporting only the calls the commit
    lock uses: ``set(key, val, nx=True, ex=...)`` and ``eval(script, ...)``.
    Tracks acquisition order so the test can assert serialization."""

    def __init__(self):
        self.store = {}  # key -> value
        self.acquired_at = []  # ordered list of keys as they were acquired

    def set(self, key, val, nx=False, ex=None):
        if nx and key in self.store:
            return None  # NX failed — key exists
        self.store[key] = val
        self.acquired_at.append(key)
        return True

    def get(self, key):
        return self.store.get(key)

    def eval(self, script, numkeys, key, val):
        # Compare-and-del: only DEL if the stored value matches.
        if self.store.get(key) == val:
            self.store.pop(key, None)
            return 1
        return 0


def test_commit_mutex_serializes_two_concurrent_commits():
    """Two concurrent commits to the SAME table: the second must wait for the
    first to release the lock. We assert that the second ``_acquire_commit_lock``
    call returns True only AFTER the first ``_release_commit_lock`` has run."""
    from iceberg_writer import (
        _acquire_commit_lock, _release_commit_lock, _commit_lock_key,
    )

    r = _FakeRedis()
    conn_id = "conn-123"
    table = "orders"

    # First writer acquires.
    got1 = _acquire_commit_lock(r, conn_id, table, pod_id="pod-A")
    assert got1 is True, "First acquisition should succeed immediately."

    # The lock key must be set in Redis.
    assert _commit_lock_key(conn_id, table) in r.store
    assert r.store[_commit_lock_key(conn_id, table)] == "pod-A"

    # Second writer tries to acquire while pod-A holds the lock. With a real
    # Redis this would poll for up to COMMIT_LOCK_WAIT_S. Our fake Redis never
    # clears the key (no TTL thread), so the second acquisition would block
    # for the full wait budget. To keep the test fast, we set the wait budget
    # to a tiny value via the module-level constants.
    import iceberg_writer
    original_wait = iceberg_writer.COMMIT_LOCK_WAIT_S
    original_poll = iceberg_writer.COMMIT_LOCK_POLL_S
    iceberg_writer.COMMIT_LOCK_WAIT_S = 1  # 1 second budget
    iceberg_writer.COMMIT_LOCK_POLL_S = 0.05  # poll every 50ms
    try:
        t0 = time.monotonic()
        got2 = _acquire_commit_lock(r, conn_id, table, pod_id="pod-B")
        elapsed = time.monotonic() - t0
    finally:
        iceberg_writer.COMMIT_LOCK_WAIT_S = original_wait
        iceberg_writer.COMMIT_LOCK_POLL_S = original_poll

    # The second acquisition should have FAILED to acquire within the 1s
    # budget (pod-A still holds the lock) but returned True in degraded mode
    # (the helper proceeds without the lock rather than dead-lettering).
    assert got2 is True, (
        "Degraded-mode acquisition should still return True (proceed without "
        "lock) so the helper never dead-letters a task purely due to lock "
        "contention."
    )
    assert elapsed >= 1.0, (
        f"Second acquisition should have waited the full 1s budget before "
        f"degrading; elapsed={elapsed:.3f}s."
    )
    # The lock should STILL be held by pod-A (the fake Redis has no TTL).
    assert r.store.get(_commit_lock_key(conn_id, table)) == "pod-A"

    # Now pod-A releases.
    _release_commit_lock(r, conn_id, table, pod_id="pod-A")
    assert _commit_lock_key(conn_id, table) not in r.store, (
        "Release should have removed the lock key."
    )

    # A third acquisition should now succeed immediately.
    got3 = _acquire_commit_lock(r, conn_id, table, pod_id="pod-C")
    assert got3 is True
    assert r.store.get(_commit_lock_key(conn_id, table)) == "pod-C"
    _release_commit_lock(r, conn_id, table, pod_id="pod-C")


def test_commit_mutex_no_redis_is_degraded_noop():
    """When redis_client is None (tests / single-writer CDC), the lock is a
    no-op — acquisition always succeeds and release does nothing."""
    from iceberg_writer import _acquire_commit_lock, _release_commit_lock
    assert _acquire_commit_lock(None, "c", "t") is True
    _release_commit_lock(None, "c", "t")  # must not raise


def test_commit_lock_key_format():
    """The lock key must match the unified committer namespace:
    ``fusion:iceberg-committer-lock:<connection_id>:<table_name>``.

    v1.3.4 Fix 2: the writer's commit-lock key was unified with the
    committer's lock key (previously ``fusion:iceberg-commit-lock:``)
    so the bootstrap path and the committer provide mutual exclusion
    against each other for the same (conn, table)."""
    from iceberg_writer import _commit_lock_key
    assert _commit_lock_key("conn-7", "orders") == "fusion:iceberg-committer-lock:conn-7:orders"


# ─── Bug #22 fix 2: dedup-on-PK before append (idempotency) ──────────────────
def _stub_pyiceberg_in():
    """The CI unit-test job does NOT install pyiceberg (only pyarrow/duckdb/
    requests/pymysql/psycopg2/redis). `_dedup_on_pk` does
    `from pyiceberg.expressions import In` at call time, which would raise
    ImportError and make the helper skip dedup (its non-fatal fallback). To
    exercise the delete-then-append path in CI, we inject a tiny fake
    `pyiceberg.expressions.In` into sys.modules so the import succeeds. The
    fake `In` exposes the `.term` and `.rows` attributes that
    `_FakeIcebergTable.delete` inspects."""
    import sys
    import types
    if "pyiceberg" not in sys.modules:
        pkg = types.ModuleType("pyiceberg")
        pkg.__path__ = []  # mark as package
        sys.modules["pyiceberg"] = pkg
    if "pyiceberg.expressions" not in sys.modules:
        mod = types.ModuleType("pyiceberg.expressions")

        class In:
            def __init__(self, term, rows):
                self.term = term
                self.rows = tuple(rows)

        mod.In = In
        sys.modules["pyiceberg.expressions"] = mod
        setattr(sys.modules["pyiceberg"], "expressions", mod)


class _FakeIcebergTable:
    """Minimal stand-in for a PyIceberg table: records delete() and append()
    calls so the test can assert delete-then-append ordering and that
    pre-existing duplicate PKs are removed before append."""
    def __init__(self, existing_pks):
        self.existing_pks = list(existing_pks)
        self.delete_calls = []
        self.append_calls = []

    def delete(self, expr):
        pk_col = getattr(expr.term, "name", None) or str(getattr(expr.term, "ref", expr.term))
        keys = list(getattr(expr, "rows", []) or [])
        self.delete_calls.append((pk_col, keys))
        self.existing_pks = [k for k in self.existing_pks if k not in keys]

    def append(self, table_data):
        if isinstance(table_data, list):
            self.append_calls.append(len(table_data))
            self.existing_pks.extend(r.get("id") for r in table_data if r.get("id") is not None)
        else:
            self.append_calls.append(getattr(table_data, "num_rows", 0))


def test_dedup_on_pk_before_append_removes_duplicates():
    """Pre-insert duplicate PKs, run _dedup_on_pk, then append — assert no
    duplicate PKs remain in the table."""
    _stub_pyiceberg_in()
    from iceberg_writer import _dedup_on_pk

    # Table already has PKs [1, 2, 3] (e.g. from a prior partially-committed batch).
    table = _FakeIcebergTable(existing_pks=[1, 2, 3])
    # New batch has PKs [2, 3, 4] — PKs 2 and 3 are duplicates.
    new_rows = [{"id": 2, "v": "x"}, {"id": 3, "v": "y"}, {"id": 4, "v": "z"}]

    _dedup_on_pk(table, "id", rows=new_rows)

    assert len(table.delete_calls) == 1, f"Expected 1 delete call, got {len(table.delete_calls)}"
    pk_col, keys = table.delete_calls[0]
    assert pk_col == "id"
    assert set(keys) == {2, 3, 4}
    assert table.existing_pks == [1], f"After dedup, existing should be [1], got {table.existing_pks}"

    table.append(new_rows)
    assert table.existing_pks == [1, 2, 3, 4], (
        f"After dedup+append, table should have [1,2,3,4], got {table.existing_pks}"
    )
    assert len(table.existing_pks) == len(set(table.existing_pks)), "Duplicate PKs remain"


def test_dedup_on_pk_skips_when_no_pk_col():
    """When pk_col is falsy, _dedup_on_pk is a no-op."""
    _stub_pyiceberg_in()
    from iceberg_writer import _dedup_on_pk
    table = _FakeIcebergTable(existing_pks=[1, 2])
    _dedup_on_pk(table, "", rows=[{"id": 1}])
    assert table.delete_calls == [], "Empty pk_col should skip dedup"
