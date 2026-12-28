"""Lag in ``GET /connections/{id}/stats``: seconds and events are separate, unknown is None."""
import json

import pytest

from app.api import connections

NOW_MS = 1_700_000_000_000


class FakeRedis:
    def __init__(self, ages_s=(), fail=()):
        # oldest first
        self.entries = [(f"{NOW_MS - int(a * 1000)}-0", {}) for a in ages_s]
        self.fail = set(fail)

    def _check(self, op):
        if op in self.fail:
            raise ConnectionError(op)

    def get(self, key):
        self._check("get")
        return json.dumps({"events_per_sec": 10, "events_last_hour": 500})

    def xlen(self, key):
        self._check("xlen")
        return len(self.entries)

    def xrange(self, key, count=None):
        self._check("xrange")
        return self.entries[:count]

    def time(self):
        return (NOW_MS // 1000, 0)


def _stats(monkeypatch, fake):
    import redis

    monkeypatch.setattr(redis, "from_url", lambda *a, **k: fake)
    return connections._compute_cdc_live_stats("c1")


@pytest.mark.parametrize(
    "fake, lag_events, lag_seconds",
    [
        (FakeRedis(), 0, 0.0),
        # 3 events, oldest 236 s old: seconds is an age, not the event count
        (FakeRedis(ages_s=[236, 5, 1]), 3, 236.0),
        (FakeRedis(ages_s=[236], fail=["xrange"]), 1, None),
        (FakeRedis(ages_s=[236], fail=["xlen"]), None, None),
    ],
)
def test_sink_lag(monkeypatch, fake, lag_events, lag_seconds):
    stats = _stats(monkeypatch, fake)
    assert stats["lag_events"] == lag_events
    assert stats["lag_seconds"] == lag_seconds
    assert stats["events_per_hour"] == 36000


def test_redis_down_is_unknown_not_zero(monkeypatch):
    stats = _stats(monkeypatch, FakeRedis(fail=["get"]))
    assert stats == {"events_per_hour": None, "lag_seconds": None, "lag_events": None}


class UnreadStream(FakeRedis):
    """A stream of the Python writer that nothing has read yet: its group stands at 0-0."""

    def get(self, key):
        return None

    def exists(self, key):
        return key.startswith("fusion:transforms:")

    def xinfo_groups(self, key):
        return [{"name": "workers", "last-delivered-id": "0-0", "entries-read": None}]

    def xinfo_stream(self, key):
        return {"last-generated-id": self.entries[-1][0]}

    def hgetall(self, key):
        return {}

    def hset(self, key, mapping):
        pass

    def expire(self, key, seconds):
        pass


def test_nothing_read_yet_is_the_age_of_the_oldest_change_not_the_time_since_1970(monkeypatch):
    assert _stats(monkeypatch, UnreadStream(ages_s=[90, 30]))["lag_seconds"] == 90.0
    assert _stats(monkeypatch, UnreadStream(ages_s=[90, 30], fail=["xrange"]))["lag_seconds"] is None
