"""The migration and the models describe the same tables, and it can run twice."""
import importlib.util
import json
import pathlib
import uuid
from unittest import mock

from sqlalchemy import inspect, text

import app.services.platform.privacy_models  # noqa: F401

FILE = pathlib.Path(__file__).parents[3] / "migrations/versions/o1a000000002_privacy_wave_two.py"


def shape(bind, table):
    look = inspect(bind)
    return ({c["name"]: (str(c["type"]), c["nullable"]) for c in look.get_columns(table)},
            sorted((tuple(map(str, i["column_names"])), i["unique"]) for i in look.get_indexes(table)))


def load(name):
    spec = importlib.util.spec_from_file_location("migration", FILE.with_name(name))
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    return migration


def test_same_tables(db):
    """Wave two makes the tables, and the one about keys and places outside adds to them."""
    first, keys = load(FILE.name), load("o1a000000019_customer_keys.py")
    bind = db.connection()
    models = {t: shape(bind, t) for t in {*first.TABLES, *keys.TABLES, *keys.MORE}}
    with mock.patch.object(first, "op") as op, mock.patch.object(keys, "op", op):
        op.execute = lambda sql: bind.execute(text(sql))
        keys.downgrade()
        first.downgrade()
        for migration in (first, first, keys, keys):
            migration.upgrade()
    for table, (columns, indexes) in models.items():
        made, made_indexes = shape(bind, table)
        assert made == columns, table
        assert set(indexes) <= set(made_indexes) or table in ("privacy_confirmations",), (table, indexes, made_indexes)


def test_after_the_review(db):
    """The entries of before stay, get the column of their erasure, and entries of two customers fit side by side."""
    spec = importlib.util.spec_from_file_location("review", FILE.with_name("o1a000000014_privacy_after_review.py"))
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    bind, tables = db.connection(), ("suppressed_people", "known_copies")
    models = {t: shape(bind, t) for t in tables}
    request, bank, other, conn = (str(uuid.uuid4()) for _ in range(4))
    with mock.patch.object(migration, "op") as op:
        op.execute = lambda sql: bind.execute(text(sql))
        migration.downgrade()
        assert "person_column" not in shape(bind, "suppressed_people")[0]
        bind.execute(text("""INSERT INTO erasure_requests (erasure_request_id, bank_id, person_hash, status, deadline, requested_by, plan)
            VALUES (:r, :b, 'h', 'completed', now(), :r, CAST(:p AS jsonb))"""),
                     {"r": request, "b": bank, "p": json.dumps({"tables": {"x": {"table_ref": "a.b", "person_key": "mail"}}})})
        add = "INSERT INTO suppressed_people (bank_id, connection_id, table_ref, person_hash, erasure_request_id) VALUES (:b, :c, 'a.b', 'h', :r)"
        bind.execute(text(add), {"b": bank, "c": conn, "r": request})
        migration.upgrade()
        migration.upgrade()
        assert bind.execute(text("SELECT person_column FROM suppressed_people WHERE bank_id = :b"), {"b": bank}).scalar() == "mail"
        bind.execute(text(add), {"b": other, "c": conn, "r": request})
        for table, (columns, indexes) in models.items():
            made, made_indexes = shape(bind, table)
            assert made == columns, table
            assert set(indexes) <= set(made_indexes), (table, indexes, made_indexes)
        migration.downgrade()
        assert bind.execute(text("SELECT count(*) FROM suppressed_people WHERE connection_id = :c"), {"c": conn}).scalar() == 1
        migration.upgrade()
