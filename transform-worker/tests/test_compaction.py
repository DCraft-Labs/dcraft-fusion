"""v1.2.25 Task 5 — manifest compaction + Task 7 delete-after-commit defaults.
Updated after the pyiceberg 0.7.1 -> 0.11.1 upgrade (real
table.maintenance.expire_snapshots() support — see iceberg_writer.py's
compact_manifests docstring for the full rationale and what was wrong
with the old 0.7.1-era assumptions).

Verifies:
- ``IcebergWriter.compact_manifests`` does NOT crash when a pyiceberg
  version lacks ``rewrite_manifests`` / ``table.maintenance`` (falls back
  to logging a note; no version has ever shipped rewrite_manifests()).
- ``IcebergWriter.compact_manifests`` calls the REAL
  ``table.maintenance.expire_snapshots().by_ids(...).commit()`` API when
  available (pyiceberg 0.11+), expiring everything except the
  ``keep_snapshots`` most recent snapshots.
- ``_build_table_properties`` defaults ``commit.manifest.min-count-to-merge=1``
  (kept only as a harmless no-op placeholder — confirmed via source
  inspection that no pyiceberg version reads it) and
  ``write.metadata.delete-after-commit.enabled=true`` for initial-load
  destinations (Task 5 + Task 7).
"""
from __future__ import annotations

from unittest.mock import MagicMock, patch


def _make_snapshot(snapshot_id, timestamp_ms):
    s = MagicMock()
    s.snapshot_id = snapshot_id
    s.timestamp_ms = timestamp_ms
    return s


def test_compact_manifests_does_not_crash_without_maintenance_api():
    """A pyiceberg version with neither rewrite_manifests nor table.maintenance
    (e.g. 0.7.1) must degrade gracefully (log + return), not raise.
    """
    from iceberg_writer import IcebergWriter

    fake_table = MagicMock(spec=[])  # no rewrite_manifests / maintenance attrs
    fake_catalog = MagicMock()
    fake_catalog.load_table.return_value = fake_table

    with patch.object(IcebergWriter, "_ensure_namespace", return_value=None):
        writer = IcebergWriter.__new__(IcebergWriter)
        writer.catalog = fake_catalog
        writer.namespace = "default"
        writer.warehouse = ""
        writer.dest_config = {}

    result = writer.compact_manifests("users", keep_snapshots=5)
    assert result["table"] == "users"
    assert result["rewrote_manifests"] is False
    assert result["expired_snapshots"] is False
    assert "no version has ever shipped it" in result["note"] or "upgrade to 0.11+" in result["note"]


def test_compact_manifests_uses_new_api_when_available():
    """pyiceberg 0.11+: compact_manifests must call the REAL
    table.maintenance.expire_snapshots().by_ids(...).commit() chain,
    expiring every snapshot except the keep_snapshots most recent ones.
    rewrite_manifests still never fires — no pyiceberg version has one.
    """
    from iceberg_writer import IcebergWriter

    # 5 snapshots, newest first when sorted by timestamp_ms.
    snapshots = [_make_snapshot(i, 1000 + i) for i in range(5)]
    fake_table = MagicMock(spec=["snapshots", "maintenance"])
    fake_table.snapshots.return_value = snapshots
    expire_builder = fake_table.maintenance.expire_snapshots.return_value
    by_ids_result = expire_builder.by_ids.return_value

    fake_catalog = MagicMock()
    fake_catalog.load_table.return_value = fake_table

    writer = IcebergWriter.__new__(IcebergWriter)
    writer.catalog = fake_catalog
    writer.namespace = "default"
    writer.warehouse = ""
    writer.dest_config = {}

    result = writer.compact_manifests("users", keep_snapshots=3)
    assert result["rewrote_manifests"] is False  # never available in any pyiceberg version
    assert result["expired_snapshots"] is True
    # Keep the 3 newest (ids 2,3,4) -> expire the 2 oldest (ids 0,1).
    fake_table.maintenance.expire_snapshots.assert_called_once()
    expire_builder.by_ids.assert_called_once()
    expired_ids = set(expire_builder.by_ids.call_args[0][0])
    assert expired_ids == {0, 1}
    by_ids_result.commit.assert_called_once()


def test_build_table_properties_defaults_for_initial_load():
    """Task 5 + Task 7: initial-load destinations get manifest auto-merge +
    delete-after-commit by default so a long load does not degrade.
    """
    from iceberg_writer import _build_table_properties

    props = _build_table_properties({"initial_load_destination": True})
    assert props["commit.manifest.min-count-to-merge"] == "1", (
        f"Task 5: expected commit.manifest.min-count-to-merge=1, got {props}"
    )
    assert props["write.metadata.delete-after-commit.enabled"] == "true", (
        f"Task 7: expected delete-after-commit=true, got {props}"
    )


def test_build_table_properties_operator_can_opt_out():
    """Task 7: an operator can disable delete-after-commit by setting
    write_metadata_delete_after_commit=false explicitly.
    """
    from iceberg_writer import _build_table_properties

    props = _build_table_properties({
        "initial_load_destination": True,
        "write_metadata_delete_after_commit": False,
    })
    # The explicit False wins (setdefault does not overwrite the existing
    # write.metadata.delete-after-commit.enabled key because the legacy
    # branch only adds it when write_metadata_delete_after_commit is truthy).
    assert "write.metadata.delete-after-commit.enabled" not in props or \
        props.get("write.metadata.delete-after-commit.enabled") != "true"
