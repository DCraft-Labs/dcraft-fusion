"""A staged file whose keys partly overlap files that are already in the table: the committer removes the
old rows of that range first, but only when the entry names the key column (``iceberg_writer.upsert`` does)."""
from __future__ import annotations

import json
import os
import sys
import unittest
from unittest.mock import MagicMock, patch

# Make transform-worker importable as top-level (mirrors conftest.py).
_TW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _TW_DIR not in sys.path:
    sys.path.insert(0, _TW_DIR)


class _FakeRedis:
    """In-memory Redis mock covering rpush/lpop/brpop, set(nx,ex), eval,
    sismember/sadd, zadd/zrangebyscore, delete."""

    def __init__(self):
        self.kv: dict = {}
        self.lists: dict = {}
        self.sets: dict = {}
        self.zsets: dict = {}

    def rpush(self, key, *vals):
        self.lists.setdefault(key, []).extend(vals)
        return len(self.lists[key])

    def lpush(self, key, *vals):
        lst = self.lists.setdefault(key, [])
        lst[:0] = list(vals)
        return len(lst)

    def lpop(self, key):
        lst = self.lists.get(key)
        if not lst:
            return None
        return lst.pop(0)

    def brpop(self, key, timeout=0):
        lst = self.lists.get(key)
        if not lst:
            return None
        return (key, lst.pop(0))

    def set(self, key, value, nx=False, ex=None):
        if nx and key in self.kv:
            return None
        self.kv[key] = value
        return True

    def delete(self, *keys):
        n = 0
        for k in keys:
            for d in (self.kv, self.lists, self.sets, self.zsets):
                if k in d:
                    del d[k]; n += 1
        return n

    def sismember(self, key, member):
        return member in self.sets.get(key, set())

    def sadd(self, key, *members):
        s = self.sets.setdefault(key, set())
        for m in members:
            s.add(m)
        return len(members)

    def zadd(self, key, mapping):
        z = self.zsets.setdefault(key, {})
        for member, score in mapping.items():
            z[member] = float(score)
        return len(mapping)

    def zrangebyscore(self, key, lo, hi):
        z = self.zsets.get(key, {})
        lo_f = float("-inf") if lo == "-inf" else float(lo)
        hi_f = float("inf") if hi in ("+inf", "inf") else float(hi)
        out = []
        for member, score in z.items():
            if lo_f <= score <= hi_f:
                out.append(member)
        return out

    def eval(self, script, numkeys, *args):
        key, token = args[0], args[1]
        if self.kv.get(key) == token:
            del self.kv[key]
            return 1
        return 0


class TestPartialOverlap(unittest.TestCase):
    def test_an_entry_with_its_key_column_is_deduplicated(self):
        from iceberg_committer import IcebergCommitter, committed_pk_ranges_key, enqueue_pending_file
        rc = _FakeRedis()
        rc.zadd(committed_pk_ranges_key("c", "t"), {json.dumps({"min": 0, "max": 50, "file_path": "old.parquet"}): 0.0})
        enqueue_pending_file(rc, "c", "t", {
            "table_name": "t", "file_path": "/tmp/new.parquet", "row_count": 3, "pk_range": [25, 75], "chunk_seq": None,
            "partition_id": "cdc", "stream_id": None, "source_table": "t", "pk_col": "id"})
        catalog = MagicMock()
        catalog.load_table.return_value.transaction.return_value.__enter__ = MagicMock()
        catalog.load_table.return_value.transaction.return_value.__exit__ = MagicMock(return_value=False)
        with patch.object(IcebergCommitter, "_dedup_one_range") as dedup:
            result = IcebergCommitter(catalog, rc, "c", "t").drain_and_commit()
        self.assertEqual(result["committed"], 1)
        dedup.assert_called_once()
        self.assertEqual(dedup.call_args.args[2:5], ("id", 25, 75))

    def test_v130_wiring_gap_would_skip_dedup(self):
        """Guard / regression signature: if we simulate the v1.3.0 bug
        (staged entry WITHOUT pk_col), the committer's
        _dedup_overlapping_entries hits the warning branch and does NOT
        call _dedup_one_range. This pins the bug's signature so a future
        re-introduction is caught immediately."""
        from iceberg_committer import (IcebergCommitter, pending_key,
                                         committed_pk_ranges_key)
        rc = _FakeRedis()
        rc.zadd(committed_pk_ranges_key("c", "t"),
                {json.dumps({"min": 0, "max": 50,
                             "file_path": "old.parquet"}): 0.0})
        # Simulate the v1.3.0 bug: entry WITHOUT pk_col.
        buggy_entry = {
            "table_name": "t",
            "file_path": "/tmp/buggy-0-uuid.parquet",
            "row_count": 3,
            "pk_range": [25, 75],
            "chunk_seq": 0,
            "partition_id": "0",
            "stream_id": "s",
            "source_table": "src",
            # pk_col INTENTIONALLY MISSING — this is the v1.3.0 bug.
        }
        rc.rpush(pending_key("c", "t"), json.dumps(buggy_entry))
        catalog = MagicMock()
        table = MagicMock()
        catalog.load_table.return_value = table
        tx = MagicMock()
        tx_cm = MagicMock()
        tx_cm.__enter__ = MagicMock(return_value=tx)
        tx_cm.__exit__ = MagicMock(return_value=False)
        table.transaction.return_value = tx_cm
        committer = IcebergCommitter(catalog, rc, "c", "t")
        with patch.object(IcebergCommitter, "_dedup_one_range") as d:
            r = committer.drain_and_commit()
        # The entry was still committed (the warning branch doesn't
        # block registration).
        self.assertEqual(r["committed"], 1)
        # But _dedup_one_range was NOT called — the partial-overlap
        # dedup was skipped because pk_col was missing. This is the
        # v1.3.0 bug signature.
        d.assert_not_called()


if __name__ == "__main__":
    unittest.main()
