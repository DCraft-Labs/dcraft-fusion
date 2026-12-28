"""v1.3.2 Bug A + Bug B — integration tests: dest unwrap before IcebergWriter."""
from __future__ import annotations
import os, sys, unittest
from unittest.mock import MagicMock
_TW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _TW_DIR not in sys.path: sys.path.insert(0, _TW_DIR)
_NESSIE_DEST = {"connector_type": "iceberg", "connection_config": {
    "catalog_type": "nessie", "nessie_uri": "http://nessie:19120/iceberg",
    "nessie_ref": "main", "warehouse": "s3://lake/wh",
    "s3_endpoint": "http://minio:9000", "s3_access_key_id": "minio",
    "s3_secret_access_key": "minio123", "s3_region": "us-east-1", "auth_mode": "static"}}
class TestRealLoadCatalogDestUnwrap(unittest.TestCase):
    @staticmethod
    def _install_fake_pyiceberg():
        import types
        m = types.ModuleType("pyiceberg.catalog")
        fl = MagicMock(name="pyiceberg.load_catalog")
        m.load_catalog = fl
        pm = types.ModuleType("pyiceberg"); pm.catalog = m
        sys.modules["pyiceberg"] = pm; sys.modules["pyiceberg.catalog"] = m
        def _c():
            sys.modules.pop("pyiceberg", None); sys.modules.pop("pyiceberg.catalog", None)
        return fl, _c
    def test_unwrapped_dict_picks_nessie_branch_no_keyerror(self):
        from iceberg_writer import load_catalog
        fl, c = self._install_fake_pyiceberg()
        try: cat = load_catalog(_NESSIE_DEST["connection_config"])
        finally: c()
        self.assertIs(cat, fl.return_value); fl.assert_called_once()
        _, kw = fl.call_args
        self.assertEqual(kw.get("uri"), "http://nessie:19120/iceberg")
        self.assertEqual(kw.get("ref"), "main")
        self.assertEqual(kw.get("warehouse"), "s3://lake/wh")
    def test_wrapper_dict_raises_keyerror_catalog_uri(self):
        from iceberg_writer import load_catalog
        fl, c = self._install_fake_pyiceberg()
        try:
            with self.assertRaises(KeyError) as cm: load_catalog(_NESSIE_DEST)
        finally: c()
        self.assertEqual(str(cm.exception), "'catalog_uri'")
        fl.assert_not_called()
    def test_unwrapped_rest_dict_picks_rest_branch_no_keyerror(self):
        from iceberg_writer import load_catalog
        fl, c = self._install_fake_pyiceberg()
        try: cat = load_catalog({"catalog_type": "rest", "catalog_uri": "http://rest:8181", "warehouse": "s3://lake/wh"})
        finally: c()
        self.assertIs(cat, fl.return_value)
        _, kw = fl.call_args
        self.assertEqual(kw.get("uri"), "http://rest:8181")
if __name__ == "__main__": unittest.main()
