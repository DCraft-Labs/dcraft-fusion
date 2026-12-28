"""The table property ``commit.manifest.min-count-to-merge`` of the older Iceberg writer."""
import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


class TestManifestPropertyStillSet(unittest.TestCase):
    """§8 item 4: commit.manifest.min-count-to-merge=1 is still set in
    _build_table_properties (kept as a no-op placeholder on PyIceberg 0.7.1;
    the real fix is the v1.2.39 single-committer redesign)."""

    def test_property_present_for_initial_load_destination(self):
        from iceberg_writer import _build_table_properties
        props = _build_table_properties({"initial_load_destination": True})
        self.assertIn("commit.manifest.min-count-to-merge", props)
        self.assertEqual(props["commit.manifest.min-count-to-merge"], "1")

    def test_property_absent_when_not_initial_load_destination(self):
        from iceberg_writer import _build_table_properties
        props = _build_table_properties({"initial_load_destination": False})
        self.assertNotIn("commit.manifest.min-count-to-merge", props)


if __name__ == "__main__":
    unittest.main()
