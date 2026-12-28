"""Tasks of event format 1 that wait in Redis are not written when their connection has columns to store encrypted."""
import json
import os
import sys
from types import SimpleNamespace

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
import cdc_stream_consumer  # noqa: E402

TASK = {"type": "cdc_transform", "connection_id": "c", "dest_schema": "sales", "dest_table": "people",
        "events": [{"op": "INSERT", "after": {"id": 1, "mail": "canary"}}]}


class Redis:
    """One stream with one task."""

    def __init__(self):
        self.reads, self.done = 0, []

    def xgroup_create(self, *_, **__):
        pass

    def xreadgroup(self, group, name, streams, **_):
        self.reads += 1
        return [[next(iter(streams)), [("1-1", {"task": json.dumps(TASK)})]]]

    def set(self, *_, **__):
        return True

    def eval(self, *_):
        return 1

    def xack(self, _stream, _group, *ids):
        self.done += ids


@pytest.fixture
def old_worker(monkeypatch):
    """A worker of format 1, and what the control plane answers it."""
    httpx = pytest.importorskip("httpx")
    said, written, redis, real = {}, [], Redis(), httpx.Client

    def answer(request):
        if said["status"] is None:
            raise httpx.ConnectError("away", request=request)
        return httpx.Response(said["status"], json={"mode": "per_event", "max_events": 1, "max_wait_minutes": 1, "encrypted_tables": said["encrypted"]})

    monkeypatch.setattr(httpx, "Client", lambda **_: real(transport=httpx.MockTransport(answer)))
    monkeypatch.setattr(cdc_stream_consumer, "BATCH_CONFIG_CACHE_TTL", 0)
    consumer = cdc_stream_consumer.CDCStreamConsumer(redis, "http://cp", "t", "w", concurrency=1)

    def poll(status=None, encrypted=()):
        said.update(status=status, encrypted=list(encrypted))
        written.clear()
        redis.reads = 0
        consumer._poll_and_process_one("c", 0, "me", written.append)
        return len(written)

    return SimpleNamespace(poll=poll, redis=redis)


def test_the_old_writer_waits(old_worker):
    assert old_worker.poll() == 0 and old_worker.redis.reads == 0, "it does not know yet whether something must be encrypted"
    assert old_worker.poll(200) == 1
    assert old_worker.poll(200, ["sales.people"]) == 0
    assert old_worker.redis.reads == 0, "the tasks stay in Redis and are not counted as failed"
    assert old_worker.poll() == 0 and old_worker.poll(503) == 0, "what was said last still holds"
    assert old_worker.poll(200) == 1
    assert old_worker.poll(503) == 1, "an outage alone stops nothing"


def test_old_tasks_in_a_worker_of_the_new_format():
    pytest.importorskip("duckdb")
    import postgres_events
    tables, written = ["sales.people"], []

    def get(path):
        assert path == "/connections/c/cdc-batch-config"
        return {"encrypted_tables": tables}

    delivery = postgres_events.Delivery("c", Redis(), SimpleNamespace(get=get), None, written.append)
    with pytest.raises(RuntimeError, match="stored encrypted") as stopped:
        delivery._old(TASK)
    assert not written and "canary" not in str(stopped.value)
    tables.clear()
    delivery._old(TASK)
    assert written == [TASK]
