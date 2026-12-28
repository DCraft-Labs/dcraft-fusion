"""First loads that an older release left in Redis hold the passwords of both databases. The worker removes them when it starts."""
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
os.environ.setdefault("REDIS_URL", "redis://localhost:6379")
for needed in ("redis", "duckdb", "pyarrow", "psycopg2"):
    pytest.importorskip(needed)

from worker import clean_dead_loads, drop_old_loads  # noqa: E402

CANARY = "CANARY-PASSWORD"


class Redis:
    def __init__(self, **keys):
        self.keys = {name.replace("__", ":"): value for name, value in keys.items()}

    def scan_iter(self, match, count):
        return [k for k in self.keys if k == match or match.endswith("*") and k.startswith(match[:-1])]

    def type(self, key):
        return "list" if isinstance(self.keys[key], list) else "stream"

    def llen(self, key):
        return len(self.keys[key])

    def delete(self, key):
        del self.keys[key]

    def lrange(self, key, first, last):
        return list(self.keys.get(key, []))

    def lrem(self, key, count, value):
        self.keys[key].remove(value)
        return 1

    def rpush(self, key, value):
        self.keys[key].append(value)


def test_they_are_removed_and_nothing_else(caplog):
    task = json.dumps({"type": "initial_load", "source": {"password": CANARY}})
    r = Redis(**{"fusion__transforms__high": [task, task], "fusion__transforms__in-flight__w1": [task], "fusion__transforms__stream__c": {},
                 "fusion__transforms__dead-letter": [task]})
    assert drop_old_loads(r) == 3
    assert sorted(r.keys) == ["fusion:transforms:dead-letter", "fusion:transforms:stream:c"]
    assert "needs a reload" in caplog.text and CANARY not in caplog.text
    caplog.clear()
    assert drop_old_loads(r) == 0 and not caplog.text


def test_failed_parts_keep_their_name_and_lose_the_password():
    load = {"task_id": "1", "connection_id": "c", "type": "initial_load", "reason": "gone",
            "payload": json.dumps({"source_schema": "shop", "source_table": "users", "source": {"password": CANARY}})}
    change = json.dumps({"task_id": "2", "type": "cdc_transform", "payload": "{}"})
    r = Redis(**{"fusion__transforms__dead-letter": [json.dumps(load), change, "not json"]})
    assert clean_dead_loads(r) == 1 and clean_dead_loads(r) == 0
    left = r.keys["fusion:transforms:dead-letter"]
    assert CANARY not in str(left) and left[:2] == [change, "not json"]
    assert json.loads(left[2]) == {**load, "payload": json.loads(left[2])["payload"]}
    assert json.loads(json.loads(left[2])["payload"]) == {"source_schema": "shop", "source_table": "users"}
