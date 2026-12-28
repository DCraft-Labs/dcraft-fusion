"""A changed table stops its source with the reason until somebody has decided, and nothing is lost meanwhile.

    cd cdc-worker-rust && cargo build && cd ..
    python -m pytest tests/integration/test_waits_for_a_decision.py --noconftest -k mysql
"""
from __future__ import annotations

import pytest

from test_copy_once import begin, worker
from test_reload_keeps_deletes import pytestmark, start, until  # noqa: F401

REASON = "items changed: The column name is called title now."
RENAME = {"mariadb": "ALTER TABLE items CHANGE name title VARCHAR(40)", "mysql": "ALTER TABLE items RENAME COLUMN name TO title", "postgres": "ALTER TABLE items RENAME COLUMN name TO title"}


@pytest.mark.parametrize("kind", list(RENAME))
def test_it_goes_on_after_the_decision(kind, start, tmp_path):  # noqa: F811
    db, plane, copy, port, mode = begin(kind, start, log=True)
    plane.refuse = lambda columns: REASON if any(c["name"] == "title" for c in columns) else None

    with worker(plane, port, mode, tmp_path):
        until("the first copy", lambda: copy.read() == db.rows() and copy.loads == 1)
        db.do("INSERT INTO items VALUES ('before', 'n')")
        db.do(RENAME[kind])
        db.do("INSERT INTO items VALUES ('after', 't')")
        until("the source stops", lambda: plane.stopped)
        assert plane.stopped == [REASON]
        assert copy.read().get("before") == "n", "what came before the change is not held"
        assert "after" not in copy.rows
        if kind == "postgres":
            ids = [t["column_ids"] for path, body in plane.told if path.endswith("/table-columns") for t in body["tables"]]
            assert ids[0]["name"] == ids[-1]["title"]
        else:
            assert [["name", "title"]] in [body.get("renamed") for path, body in plane.told if path.endswith("/report-ddl-change")]

        plane.refuse, copy.value = None, "title"
        plane.source["decided"] = "1"
        until("the rows after the change", lambda: copy.read().get("after") == "t")
        assert copy.loads == 1 and len(copy.epochs) == 1
