"""count(*) reads no column, and every other star still means "every column" for QueryFlux.

Start it with run.sh: it needs the parser that is in the QueryFlux image.
"""
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "python"))
import sitecustomize  # noqa: E402,F401
import sqlglot  # noqa: E402
from sqlglot import exp  # noqa: E402
from sqlglot.optimizer.qualify import qualify  # noqa: E402

SCHEMA = {"iceberg": {"lake": {"people": {"id": "int", "ssn": "varchar"}, "orders": {"id": "int"}}}}


def read(sql, dialect="trino", schema=SCHEMA):
    """What QueryFlux does: columns by name, or None for "every column"."""
    tree = qualify(sqlglot.parse_one(sql, dialect=dialect), schema=schema, dialect=dialect)
    return None if tree.find(exp.Star) else sorted({c.name for c in tree.find_all(exp.Column)})


class CountStar(unittest.TestCase):
    def test_columns_are_known(self):
        for dialect in ("trino", "duckdb"):
            for sql, columns in {
                "select count(*) from iceberg.lake.people": [],
                "select ssn, count(*) from iceberg.lake.people group by ssn having count(*) > 1": ["ssn"],
                "select count(*) filter (where ssn > 'a') from iceberg.lake.people": ["ssn"],
                "select id from iceberg.lake.orders where (select count(*) from iceberg.lake.people) > 1": ["id"],
                "select * from (select count(*) n from iceberg.lake.people) t": ["n"],
            }.items():
                with self.subTest(sql, dialect=dialect):
                    self.assertEqual(read(sql, dialect), columns)

    def test_a_star_that_reads_columns_stays(self):
        self.assertEqual(read("select * from iceberg.lake.people"), ["id", "ssn"])
        unknown = "select *, count(*) over () from iceberg.lake.secret"
        self.assertIsNone(read(unknown, schema={}))
        self.assertIsNone(read("select count(* exclude (id)) from iceberg.lake.people", "duckdb"))


if __name__ == "__main__":
    unittest.main()
