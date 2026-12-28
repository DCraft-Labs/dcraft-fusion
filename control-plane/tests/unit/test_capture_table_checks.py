"""Tables that would stop a whole PostgreSQL source are named before they are copied, with the lines that help."""
import psycopg2
import pytest

from app.models.connection import Connection
from app.services.platform import capture_server, capture_table_checks as checks
from capture_db import URL, itself_as_source, needs_db, world  # noqa: F401 - world is a fixture

SQL = """
CREATE SCHEMA "Shop";
CREATE TABLE "Shop".good (id int PRIMARY KEY, note text); ALTER TABLE "Shop".good REPLICA IDENTITY FULL;
CREATE TABLE "Shop"."Order" (id int PRIMARY KEY, note text);
CREATE TABLE "Shop".parts (id int, day date, PRIMARY KEY (id, day)) PARTITION BY RANGE (day);
CREATE TABLE "Shop".parts_1 PARTITION OF "Shop".parts FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
ALTER TABLE "Shop".parts REPLICA IDENTITY FULL;
CREATE UNLOGGED TABLE "Shop".fast (id int PRIMARY KEY);
CREATE VIEW "Shop".seen AS SELECT 1 AS id;
"""
ORDER = 'ALTER TABLE "Shop"."Order" REPLICA IDENTITY FULL;'
PART = 'ALTER TABLE "Shop".parts_1 REPLICA IDENTITY FULL;'


@pytest.fixture
def shop(world, monkeypatch):  # noqa: F811
    source = itself_as_source(world, monkeypatch)
    server = psycopg2.connect(URL)
    server.autocommit = True
    with server.cursor() as cur:
        cur.execute('DROP SCHEMA IF EXISTS "Shop" CASCADE')
        cur.execute(SQL)
        yield world, source, cur
        cur.execute('DROP SCHEMA "Shop" CASCADE')
    server.close()


def start(world, source, table, status="draft"):  # noqa: F811
    return world.connection(source, world.destination(), status=status, source_schema_name="Shop", source_table_name=table)[0]


def status_of(world, connection):  # noqa: F811
    world.db.rollback()
    return world.db.get(Connection, connection, populate_existing=True).status


@needs_db
def test_the_choice_of_tables_names_them(shop):
    world, source, _ = shop
    asked = [{"schema_name": "Shop", "table_name": t} for t in ("good", "Order", "parts", "fast", "seen", "gone")]
    found = world.http.post(f"/capture/sources/{source}/table-checks", json={"tables": asked}).json()
    assert {p["table"].split(".")[1] for p in found["problems"]} == {"Order", "parts", "fast", "seen", "gone"}
    assert found["sql"].splitlines() == [ORDER, PART], "a partition needs its own line"
    assert "Shop.gone does not exist at the source" in found["text"] and not found["not_checked"]
    fine = world.http.post(f"/capture/sources/{source}/table-checks", json={"tables": asked[:1]}).json()
    assert fine == {"problems": [], "text": "", "sql": "", "not_checked": ""}


@needs_db
def test_the_lines_help(shop):
    world, source, cur = shop
    names = [{"schema_name": "Shop", "table_name": t} for t in ("Order", "parts")]
    cur.execute(world.http.post(f"/capture/sources/{source}/table-checks", json={"tables": names}).json()["sql"])
    assert world.http.post(f"/capture/sources/{source}/table-checks", json={"tables": names}).json()["problems"] == []


@needs_db
def test_the_test_of_the_source_says_it(shop):
    world, source, cur = shop
    done = world.http.post(f"/sources/{source}/test-connection").json()
    assert done["status"] == "success", done
    assert {ORDER, PART} <= set(done["warning_sql"].splitlines()) or "more" in done["warning_sql"]
    assert "not ready to be copied" in done["warning"]


@needs_db
@pytest.mark.parametrize("mode", ["follow", "changes"])
def test_a_connection_does_not_start_with_such_a_table(shop, mode):
    world, source, cur = shop
    conn = start(world, source, "Order")
    assert world.http.put(f"/capture/connections/{conn}/mode", json={"copy_mode": mode}).status_code == 200
    refused = world.http.post(f"/connections/{conn}/activate", json={"validate_first": True})
    assert refused.status_code == 422 and refused.json()["detail"].endswith(ORDER), refused.text
    assert status_of(world, conn) == "draft"
    cur.execute(ORDER)
    done = world.http.post(f"/connections/{conn}/activate", json={"validate_first": True})
    assert done.status_code == 200, done.text


@needs_db
def test_neither_does_a_paused_one(shop):
    world, source, _ = shop
    conn = start(world, source, "Order", status="paused")
    assert world.http.post(f"/connections/{conn}/resume").status_code == 422
    assert world.http.patch(f"/connections/{conn}", json={"status": "active"}).status_code == 422
    assert status_of(world, conn) == "paused"


@needs_db
def test_one_copy_needs_no_log(shop):
    world, source, _ = shop
    conn = start(world, source, "Order")
    assert world.http.put(f"/capture/connections/{conn}/mode", json={"copy_mode": "once"}).status_code == 200
    assert world.http.post(f"/connections/{conn}/activate", json={}).status_code == 200
    followed = world.http.put(f"/capture/connections/{conn}/mode", json={"copy_mode": "follow"})
    assert followed.status_code == 422 and ORDER in followed.json()["detail"], "from now on it would need it"


@needs_db
def test_a_table_that_stops_the_source_is_not_added_to_a_running_connection(shop):
    world, source, cur = shop
    conn = start(world, source, "good", status="active")
    table = {"stream_name": "Order", "source_schema_name": "Shop", "source_table_name": "Order", "destination_table_name": "orders", "primary_keys": ["id"]}
    refused = world.http.post(f"/connections/{conn}/streams", json=table)
    assert refused.status_code == 422 and ORDER in refused.json()["detail"], refused.text
    off = world.http.post(f"/connections/{conn}/streams", json={**table, "is_enabled": False})
    assert off.status_code == 201, off.text
    url = f"/connections/{conn}/streams/{off.json()['stream_id']}"
    assert world.http.patch(url, json={"is_enabled": True}).status_code == 422
    assert world.all("SELECT source_table_name FROM streams WHERE connection_id = :c AND is_enabled", c=conn) == [("good",)]
    cur.execute(ORDER)
    assert world.http.patch(url, json={"is_enabled": True}).status_code == 200


@needs_db
def test_a_source_that_cannot_be_reached_is_told_by_its_worker(shop, monkeypatch):
    world, source, _ = shop

    def down(_source):
        raise RuntimeError("password=secret")

    monkeypatch.setattr(capture_server, "connect", down)
    conn = start(world, source, "Order")
    asked = world.http.post(f"/capture/sources/{source}/table-checks", json={"tables": [{"schema_name": "Shop", "table_name": "Order"}]}).json()
    assert asked["not_checked"] and "secret" not in str(asked)
    assert world.http.post(f"/connections/{conn}/activate", json={}).status_code == 200


def test_many_lines_are_cut():
    many = [checks.Problem(f"s.t{i}", "needs REPLICA IDENTITY FULL", [f"line {i}"]) for i in range(checks.MOST_LINES + 7)]
    assert checks.lines_of(many).splitlines()[-1] == "-- and 7 more"
