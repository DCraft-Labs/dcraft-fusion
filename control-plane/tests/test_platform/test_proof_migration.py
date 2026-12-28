"""The migration of the proof schedules and its models describe the same tables, and it can run twice."""
import importlib.util
import pathlib
from unittest import mock

from sqlalchemy import text

import app.models.proofs  # noqa: F401
from tests.test_platform.test_privacy_migration import shape

FILE = pathlib.Path(__file__).parents[3] / "migrations/versions/o1a000000008_proof_schedules.py"


def test_same_tables(db):
    spec = importlib.util.spec_from_file_location("proof_migration", FILE)
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    bind, tables = db.connection(), ("proof_schedules", "proof_runs")
    models = {t: shape(bind, t) for t in tables}
    with mock.patch.object(migration, "op") as op:
        op.execute = lambda sql: bind.execute(text(sql))
        migration.downgrade()
        migration.upgrade()
        migration.upgrade()
    for table, (columns, indexes) in models.items():
        made, made_indexes = shape(bind, table)
        assert made == columns, table
        assert set(indexes) <= set(made_indexes), (table, indexes, made_indexes)
