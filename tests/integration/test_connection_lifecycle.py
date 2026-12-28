"""v1.2.20: contract tests for the connection lifecycle across all
source × destination combinations.

These are NOT full end-to-end integration tests (which would need
testcontainers for Postgres/MySQL/Mongo + a Redis + a real CDC worker +
a real transform-worker — too heavy for CI). They are **contract tests**
that assert the wiring is correct for every combination:

  1. For every (source_type, dest_type) pair, the routing decision picks
     a consumer that can actually write to the destination type.
  2. A connection whose tables nobody would load is refused before it starts.

When a real testcontainer environment is available, the heavier
end-to-end tests in ``test_connection_lifecycle_e2e.py`` (TODO) will
exercise the full path. These contract tests are the regression net
that runs on every CI build.
"""
from __future__ import annotations

import sys
import types
from pathlib import Path
from unittest import mock

import pytest

REPO_ROOT = Path(__file__).resolve().parents[2]


# ---------------------------------------------------------------------------
# Load the three routing helpers directly from source (same loader as the
# routing unit tests) so this test does not import the full FastAPI app.
# ---------------------------------------------------------------------------

def _load_function(module_path: Path, func_name: str):
    import types
    mod = types.ModuleType(module_path.stem)
    mod.__file__ = str(module_path)
    src = module_path.read_text(encoding="utf-8")
    lines = src.splitlines()
    start = None
    for i, line in enumerate(lines):
        if line.startswith(f"def {func_name}("):
            start = i
            break
    if start is None:
        raise AssertionError(f"{func_name} not found in {module_path}")
    end = len(lines)
    for j in range(start + 1, len(lines)):
        if lines[j].startswith("def ") or lines[j].startswith("class "):
            end = j
            break
    snippet = "\n".join(lines[start:end])
    ns: dict = {}
    exec(compile(snippet, str(module_path), "exec"), ns)
    return ns[func_name]


ROUTING_HELPER = _load_function(
    REPO_ROOT / "cdc-workers" / "cdc_consumer.py",
    "_dest_needs_transform_worker",
)


# ---------------------------------------------------------------------------
# The 6 source × destination combinations from the audit matrix.
# Postgres + Iceberg are the seeded destinations; MySQL/Mongo destinations
# exist as connector definitions but are not seeded as actual destinations
# in the default install — they are still covered here because the routing
# rule is destination-type-driven and must handle them correctly if/when
# they are seeded.
# ---------------------------------------------------------------------------

COMBINATIONS = [
    ("mysql", "postgres"),
    ("mysql", "iceberg"),
    ("mongodb", "postgres"),
    ("mongodb", "iceberg"),
    ("postgres", "postgres"),
    ("postgres", "iceberg"),
]


CDC_CONSUMER_CAN_WRITE = {"postgres", "postgresql"}


@pytest.mark.parametrize("src_type, dest_type", COMBINATIONS)
def test_routing_picks_a_capable_consumer(src_type, dest_type):
    """Contract: for every source × destination combo, the routing decision
    must hand the connection to a consumer that can actually write to the
    destination type.

    cdc_consumer.py can only write to Postgres. So if the routing says
    "inline" (cdc_consumer.py owns it), the destination MUST be Postgres.
    Otherwise the routing must say "transform_worker" (transform-worker
    can write to Postgres/MySQL/Mongo/Iceberg).
    """
    # Default snapshot_mode is inline; also test transform_worker mode.
    for snap in ("inline", "transform_worker"):
        uses_tw = ROUTING_HELPER(dest_type, snap)
        if not uses_tw:
            assert (dest_type or "").lower() in CDC_CONSUMER_CAN_WRITE, (
                f"Routing handed {dest_type!r} (snap={snap!r}) to cdc_consumer.py, "
                f"which can only write to Postgres — this combination would "
                f"silently no-op or crash."
            )


@pytest.mark.parametrize("src_type, dest_type", COMBINATIONS)
def test_cdc_streaming_path_is_wired(src_type, dest_type):
    """Contract: every (source_type, dest_type) has a working CDC streaming
    path. Either cdc_consumer.py (postgres-inline) or transform-worker
    (everything else) consumes CDC events and writes to the destination.
    """
    uses_tw = ROUTING_HELPER(dest_type, "inline")
    if uses_tw:
        # transform-worker's CDCTransformTask handles all dest types.
        assert dest_type in {"postgres", "postgresql", "mysql", "mongodb", "iceberg"}
    else:
        # cdc_consumer.py handles only postgres.
        assert (dest_type or "").lower() in CDC_CONSUMER_CAN_WRITE


def test_every_start_asks_first_who_loads_the_tables():
    """Create, activate, resume and load again: each refuses when no worker would make the first copy."""
    src = (REPO_ROOT / "control-plane" / "app" / "api" / "connections.py").read_text(encoding="utf-8")
    for name in ("create_connection", "activate_connection", "resume_connection", "retry_initial_load"):
        body = src.split(f"async def {name}(", 1)[1].split("\n@router", 1)[0]
        assert "capture_loads.require_loader(db, connection" in body, name


# ---------------------------------------------------------------------------
# Helpers to import a module from a file path without dragging the whole
# app's import graph.
# ---------------------------------------------------------------------------

def importlib_util_spec_for(path: Path, mod_name: str):
    import importlib.util
    spec = importlib.util.spec_from_file_location(mod_name, path)
    return spec


def importlib_util_module(spec):
    import importlib.util
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod
