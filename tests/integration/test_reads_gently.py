"""A load pauses as its source asks for, and the worker reports up to what time the log was read.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_reads_gently.py --noconftest -k mysql
"""
from __future__ import annotations

import time

import pytest

from test_copy_once import begin, worker
from test_reload_keeps_deletes import pytestmark, start, until  # noqa: F401

PAUSE = 5


@pytest.mark.parametrize("kind", ["mysql", "postgres", "mongodb-oplog", "mongodb-stream"])
def test_pauses_and_tells_how_far_it_read(kind, start, tmp_path):  # noqa: F811
    db, plane, copy, port, mode = begin(kind, start, log=True)
    plane.source["page_pause_ms"] = PAUSE * 1000
    began = time.time()
    with worker(plane, port, mode, tmp_path):
        until("the first rows", copy.read)
        first = time.monotonic()
        until("the end of the load", lambda: copy.read() == db.rows() and copy.loads == 1)
        assert time.monotonic() - first > PAUSE - 1.5

        def read_until():
            return [body["read_until_ms"] / 1000 for path, body in plane.told if path.endswith("/log-status")]

        until("the time of the log", lambda: [t for t in read_until() if began - 60 < t <= time.time() + 1], 75)
