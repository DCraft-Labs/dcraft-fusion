"""Pytest config: make ``transform-worker`` importable as a top-level
package so the tests can ``from iceberg_writer import ...`` and
``from engine import ...`` exactly like the worker process does.
"""
import os
import sys

_TW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _TW_DIR not in sys.path:
    sys.path.insert(0, _TW_DIR)

# The databases of the tests run on this machine, which a customer's database may not.
os.environ.setdefault("ALLOWED_INTERNAL_HOSTS", "127.0.0.1,localhost")
