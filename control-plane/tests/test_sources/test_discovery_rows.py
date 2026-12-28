"""The table search says how many rows PostgreSQL thinks a table has, or nothing. Never a made-up 0."""
import os
from urllib.parse import urlsplit

import psycopg2
import pytest

from app.api.sources import _discover_postgres


@pytest.fixture
def shop():
    url = os.environ.get("TEST_DATABASE_URL")
    if not url:
        pytest.skip("TEST_DATABASE_URL is not set")
    conn = psycopg2.connect(url)
    conn.autocommit = True
    with conn.cursor() as cur:
        cur.execute("DROP SCHEMA IF EXISTS found_here CASCADE; CREATE SCHEMA found_here; "
                    "CREATE TABLE found_here.counted (id int PRIMARY KEY); CREATE TABLE found_here.never_counted (id int PRIMARY KEY); "
                    "INSERT INTO found_here.counted SELECT generate_series(1, 500); ANALYZE found_here.counted")
    yield urlsplit(url)
    with conn.cursor() as cur:
        cur.execute("DROP SCHEMA found_here CASCADE")
    conn.close()


def test_rows_are_an_estimate_or_unknown(shop):
    found = _discover_postgres(shop.hostname, shop.port or 5432, shop.path[1:], shop.username, shop.password or "none")
    tables = {t["table_name"]: t for s in found["schemas"] if s["schema_name"] == "found_here" for t in s["tables"]}
    assert (tables["counted"]["row_count"], tables["counted"]["row_count_estimated"]) == (500, True)
    assert (tables["never_counted"]["row_count"], tables["never_counted"]["row_count_estimated"]) == (None, False)
