"""The migration of lineage and contracts makes the tables of the models, and can run twice."""
import importlib.util
import pathlib
from unittest import mock

from sqlalchemy import inspect, text

import app.models.contracts, app.models.lineage  # noqa: E401,F401

FILE = pathlib.Path(__file__).parents[3] / "migrations/versions/o1a000000011_lineage_and_contracts.py"


def shape(bind, table):
    look = inspect(bind)
    return ({c["name"]: (str(c["type"]), c["nullable"]) for c in look.get_columns(table)},
            sorted((tuple(map(str, i["column_names"])), i["unique"]) for i in look.get_indexes(table)))


def test_same_tables(db):
    spec = importlib.util.spec_from_file_location("migration", FILE)
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    bind = db.connection()
    models = {t: shape(bind, t) for t in migration.TABLES}
    with mock.patch.object(migration, "op") as op:
        op.execute = lambda sql: bind.execute(text(sql))
        migration.downgrade()
        migration.upgrade()
        migration.upgrade()
    for table, (columns, indexes) in models.items():
        made, made_indexes = shape(bind, table)
        assert made == columns, table
        assert set(indexes) <= set(made_indexes), (table, indexes, made_indexes)
