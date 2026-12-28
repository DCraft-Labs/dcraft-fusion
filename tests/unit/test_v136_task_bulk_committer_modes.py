"""Nobody queues first loads for the transform worker any more: such a task held the passwords of both databases in Redis."""
from __future__ import annotations

from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
QUEUE = "fusion:transforms:" + "high"


def test_only_the_worker_that_empties_the_old_queue_names_it():
    named = {str(f.relative_to(ROOT)) for folder in ("control-plane/app", "transform-worker", "cdc-workers/cdc_worker")
             for f in (ROOT / folder).rglob("*.py") if "tests" not in f.parts and QUEUE in f.read_text(encoding="utf-8")
             and "transform_bridge" not in f.name}
    assert named == {"transform-worker/worker.py"}


def test_the_loader_is_gone():
    source = (ROOT / "transform-worker" / "loader.py").read_text(encoding="utf-8")
    for name in ("InitialLoadTask", "ATTACH", "duckdb"):
        assert name not in source.replace("DuckDBTransformEngine", "").replace("via DuckDB", "")
