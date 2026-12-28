"""Unit tests for app.services.transform_scaler — the pure decision logic
behind control-plane's direct transform-worker replica scaling (Phase 3b,
replacing the stale KEDA ScaledObject).

Pure-Python only (no Redis/K8s/DB) so these run even in this sandbox's
broken-pip environment (see the task summary for what could NOT be
executed — kubernetes/redis themselves aren't importable here, but nothing
in this module needs them at import time).
"""
import os
import sys


HERE = os.path.dirname(__file__)
CP_ROOT = os.path.abspath(os.path.join(HERE, ".."))
if CP_ROOT not in sys.path:
    sys.path.insert(0, CP_ROOT)

from app.services import transform_scaler as ts  # noqa: E402


class TestComputeDesiredReplicas:
    def test_nothing_waits(self):
        assert ts.compute_desired_replicas(0, 0) == ts.MIN_REPLICAS

    def test_cdc_backlog_batches_five_per_pod(self):
        assert [ts.compute_desired_replicas(n, 99) for n in (1, 5, 6, 50)] == [1, 1, 2, 10]

    def test_no_more_writers_than_connections_that_wait(self):
        assert ts.compute_desired_replicas(10_000, 3) == 3

    def test_clamped_to_max_replicas(self):
        assert ts.compute_desired_replicas(10_000_000, 10_000) == ts.MAX_REPLICAS


class Streams:
    """Redis with three streams: nobody has looked, all scaled away, and one after deleted entries."""

    groups = {"asleep": {"name": b"transform-workers", "pending": 0, "lag": 68, "last-delivered-id": b"0-0"},
              "busy": {"name": "transform-workers", "pending": 4, "lag": None, "last-delivered-id": "7-0"},
              "idle": {"name": "transform-workers", "pending": 0, "lag": 0, "last-delivered-id": "9-0"}}

    def smembers(self, _):
        return {b"new", "asleep", "busy", "idle", "gone"}

    def xinfo_groups(self, key):
        name = key.removeprefix(ts.CDC_STREAM_KEY_PREFIX)
        if name == "gone":
            raise RuntimeError("no such key")
        return [{"name": "another-group", "pending": 1000, "lag": 1000}] + ([self.groups[name]] if name in self.groups else [])

    def xlen(self, key):
        return 5

    def xrange(self, key, min, count):
        assert min == "(7-0"
        return [1, 2]


def test_entries_that_no_writer_has_taken_are_counted():
    """Writers at zero take nothing, so counting only what they took would leave them at zero for ever."""
    assert ts._read_cdc_backlog(Streams()) == (5 + 68 + 4 + 2, 3)


def test_the_first_writer_does_not_wait_for_the_pause():
    just_now = {"direction": None, "consecutive": 0, "last_scale_ts": 1000}
    assert ts.decide_next_replicas(0, 1, just_now, now=1001)[0] == 1
    assert ts.decide_next_replicas(1, 2, just_now, now=1001)[0] == 1


class TestDecideNextReplicas:
    def _state(self, **overrides):
        state = {"direction": None, "consecutive": 0, "last_scale_ts": 0}
        state.update(overrides)
        return state

    def test_no_change_when_desired_equals_current(self):
        next_r, state = ts.decide_next_replicas(3, 3, self._state(), now=1000)
        assert next_r == 3
        assert state["direction"] is None
        assert state["consecutive"] == 0

    def test_scale_up_fires_on_first_confirming_tick_by_default(self):
        assert ts.SCALE_UP_CONSECUTIVE_TICKS == 1
        next_r, state = ts.decide_next_replicas(0, 3, self._state(), now=1000)
        assert next_r == 3
        assert state["last_scale_ts"] == 1000

    def test_scale_down_requires_multiple_consecutive_ticks(self):
        state = self._state()
        now = 0.0
        # Cooldown window must also be satisfied — start last_scale_ts far
        # enough in the past that only the consecutive-tick gate is being
        # exercised in this test.
        state["last_scale_ts"] = -10_000
        for i in range(ts.SCALE_DOWN_CONSECUTIVE_TICKS - 1):
            next_r, state = ts.decide_next_replicas(5, 2, state, now=now + i)
            assert next_r == 5, "must not scale down before enough consecutive ticks"
        next_r, state = ts.decide_next_replicas(
            5, 2, state, now=now + ts.SCALE_DOWN_CONSECUTIVE_TICKS)
        assert next_r == 2

    def test_cooldown_blocks_a_scale_even_with_enough_consecutive_ticks(self):
        state = self._state(last_scale_ts=1000)
        now = 1000 + ts.SCALE_COOLDOWN_S - 1  # still inside cooldown
        for _ in range(ts.SCALE_DOWN_CONSECUTIVE_TICKS + 2):
            next_r, state = ts.decide_next_replicas(5, 1, state, now=now)
        assert next_r == 5, "cooldown must block the scale-down even after enough ticks"

    def test_cooldown_expires_and_scale_proceeds(self):
        state = self._state(last_scale_ts=1000)
        now = 1000 + ts.SCALE_COOLDOWN_S + 1
        state["direction"] = "down"
        state["consecutive"] = ts.SCALE_DOWN_CONSECUTIVE_TICKS - 1
        next_r, state = ts.decide_next_replicas(5, 1, state, now=now)
        assert next_r == 1

    def test_direction_flip_resets_consecutive_count(self):
        # last_scale_ts is recent (10s ago, well inside SCALE_COOLDOWN_S's
        # 120s default) so the cooldown gate blocks this tick from firing
        # even though SCALE_UP_CONSECUTIVE_TICKS=1 would otherwise satisfy
        # the tick-count requirement on the very first tick after a flip —
        # that's the only way to observe the intermediate "pending" state
        # this test is actually about. (A stale last_scale_ts, as this test
        # originally used, lets the cooldown clear immediately, so the
        # scale fires on tick 1 and resets state to direction=None before
        # this test ever gets to inspect the mid-flip consecutive count —
        # a bug in the test, not in decide_next_replicas.)
        state = self._state(direction="down", consecutive=5, last_scale_ts=-10)
        # Signal flips to "up" relative to current — consecutive must
        # restart at 1, not continue from the "down" streak.
        next_r, state = ts.decide_next_replicas(2, 5, state, now=0)
        assert next_r == 2  # blocked by cooldown, not yet applied
        assert state["direction"] == "up"
        assert state["consecutive"] == 1

    def test_result_always_clamped(self):
        next_r, _ = ts.decide_next_replicas(-5, 10_000, {}, now=0)
        assert ts.MIN_REPLICAS <= next_r <= ts.MAX_REPLICAS
