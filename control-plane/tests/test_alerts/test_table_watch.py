"""Reads real tables: a PostgreSQL source and copy, and an Iceberg lake on the disk of the test."""
import os
from datetime import datetime, timedelta, timezone
from urllib.parse import urlsplit

import psycopg2
import pyarrow as pa
import pytest

from app.models.source_destination import Source
from app.models.system import Alert
from app.models.table_watch import TableCheck, TableLimit
from app.services.alerts import defaults, rules
from app.services.table_watch import copies, rounds, sources
from app.utils.crypto import encrypt_secret

from .conftest import ago

NOW = datetime.now(timezone.utc).replace(microsecond=0)


@pytest.fixture
def server():
    url = os.environ.get("TEST_DATABASE_URL")
    if not url:
        pytest.skip("TEST_DATABASE_URL is not set")
    at = urlsplit(url)
    login = {"host": at.hostname, "port": at.port or 5432, "database_name": at.path[1:], "username": at.username}
    conn = psycopg2.connect(url)
    conn.autocommit = True
    with conn.cursor() as cur:
        cur.execute("DROP SCHEMA IF EXISTS watch_from CASCADE; DROP SCHEMA IF EXISTS watch_to CASCADE; CREATE SCHEMA watch_from; CREATE SCHEMA watch_to")
        yield cur, login, encrypt_secret(at.password or "none")
        cur.execute("DROP SCHEMA watch_from CASCADE; DROP SCHEMA watch_to CASCADE")
    conn.close()


@pytest.fixture
def pair(server, make_connector, make_source, make_destination, make_connection, db_session):
    """A connection from watch_from.orders to watch_to.orders."""
    cur, login, secret = server
    from app.models.connection import Stream
    source = make_source(make_connector("source", "postgres"), source_name="Watched", password_encrypted=secret, **login)
    dest = make_destination(make_connector("destination", "postgresql"), destination_name="Watched", connection_config={**login, "password_encrypted": secret})
    conn = make_connection("active", source_id=source.source_id, destination_id=dest.destination_id, initial_load_completed=True)
    db_session.add(Stream(connection_id=conn.connection_id, stream_name="orders", sync_mode="cdc", source_schema_name="watch_from",
                          source_table_name="orders", destination_schema_name="watch_to", destination_table_name="orders", primary_keys=["id"]))
    db_session.commit()
    for schema in ("watch_from", "watch_to"):
        cur.execute(f"CREATE TABLE {schema}.orders (id int PRIMARY KEY, email text, updated_at timestamptz)")
        cur.execute(f"INSERT INTO {schema}.orders SELECT i, 'a', now() - interval '3 days' FROM generate_series(1, 1000) i; ANALYZE {schema}.orders")
    return conn


def look(db, conn):
    for check in db.query(TableCheck).filter_by(connection_id=conn.connection_id):
        check.updated_at, check.content_at = ago(6), ago(70)
    db.commit()
    assert rounds.look(db, rounds._load(db, conn.connection_id), float("inf")) == 1
    return db.query(TableCheck).filter_by(connection_id=conn.connection_id).one()


def test_a_missing_row_missing_rows_and_empty_values_raise_their_alerts(server, pair, db_session, sample_tenant, fake_redis):
    cur, db = server[0], db_session
    check = look(db, pair)
    assert (check.time_column, check.behind_since, check.row_count, check.fresh_problem, check.content_problem) == ("updated_at", None, 1000, None, None)
    cur.execute("INSERT INTO watch_from.orders VALUES (2000, 'b', now())")
    cur.execute("DELETE FROM watch_to.orders WHERE id > 400; UPDATE watch_to.orders SET email = NULL; ANALYZE watch_to.orders")
    check = look(db, pair)
    assert check.behind_since is not None and check.row_count == 400 and check.rows_before == 1000 and check.emptier["email"]["now"] == 100

    check.behind_since = ago(45)
    db.commit()
    defaults.ensure(db)
    for _ in range(2):  # the first round notes since when, the second one raises
        for rule in db.query(rules.AlertRule).filter_by(sub_tenant_id=sample_tenant).filter(rules.AlertRule.default_key.in_(("tables_behind", "lost_rows", "emptier"))):
            rule.evaluation_window_minutes = 0
            db.flush()
            rules.evaluate(db, rule)
        db.commit()
    said = {a.alert_type: a.message for a in db.query(Alert).filter_by(connection_id=pair.connection_id)}
    assert set(said) == {"tables_behind", "tables_lost_rows", "tables_emptier"}
    assert "watch_from.orders: a row of the source has been missing for 45 minutes (limit 30)" in said["tables_behind"]
    assert "400 rows, 1,000 within the last day" in said["tables_lost_rows"] and "orders.email: 100 % empty" in said["tables_emptier"]

    cur.execute("INSERT INTO watch_to.orders SELECT * FROM watch_from.orders WHERE id > 400")
    assert look(db, pair).behind_since is None


def test_a_table_that_is_not_watched_and_a_chosen_column(server, pair, db_session):
    look(db_session, pair)
    limit = TableLimit(connection_id=pair.connection_id, source_table="watch_from.orders", time_column="email")
    db_session.add(limit)
    assert "not a date or time column" in look(db_session, pair).fresh_problem
    limit.is_watched = False
    db_session.commit()
    assert rounds.look(db_session, rounds._load(db_session, pair.connection_id), float("inf")) == 0
    assert db_session.query(TableCheck).filter_by(connection_id=pair.connection_id).count() == 0


def test_a_source_that_does_not_answer_is_a_problem_and_not_a_delay(server, pair, db_session):
    look(db_session, pair)
    db_session.get(Source, pair.source_id).port = 1
    check = look(db_session, pair)
    assert "source could not be read" in check.fresh_problem and check.behind_since is None and check.row_count == 1000
    assert server[1]["username"] not in check.fresh_problem


def test_a_large_table_without_an_index_is_not_read(server, pair, db_session, monkeypatch):
    monkeypatch.setattr(sources, "SMALL_BYTES", 1)
    monkeypatch.setattr(copies, "SMALL_BYTES", 1)
    assert "has no index" in look(db_session, pair).fresh_problem
    server[0].execute("CREATE INDEX ON watch_from.orders (updated_at); CREATE INDEX ON watch_to.orders (updated_at)")
    check = look(db_session, pair)
    assert check.fresh_problem is None and check.copy_newest is not None


# ---------------------------------------------------------------- lake


@pytest.fixture
def lake(tmp_path):
    from pyiceberg.catalog.sql import SqlCatalog
    catalog = SqlCatalog("test", uri=f"sqlite:///{tmp_path}/catalog.db", warehouse=f"file://{tmp_path}")
    catalog.create_namespace("dw")
    schema = pa.schema([("_id", pa.string()), ("email", pa.string()), ("updated_at", pa.timestamp("us", tz="UTC")), ("day", pa.date32()), ("note", pa.string())])
    table = catalog.create_table("dw.orders", schema)

    def add(rows, at, email="a"):
        table.append(pa.table({"_id": ["%08x" % int(at.timestamp()) + "0" * 16] * rows, "email": [email] * rows, "updated_at": [at] * rows,
                               "day": [at.date()] * rows, "note": ["x" * 40] * rows}, schema=schema))
    return copies.Lake(catalog), add


def test_the_lake_tells_its_newest_time_from_its_metadata(lake):
    copy, add = lake
    assert copy.newest("dw.orders", "updated_at", NOW) is None
    copy.open = {}
    for days in (5, 1, 3):
        add(10, NOW - timedelta(days=days))
    assert copy.newest("dw.orders", "UPDATED_AT", NOW) == NOW - timedelta(days=1)
    assert copy.newest("dw.orders", "_id", NOW) == NOW - timedelta(days=1)
    assert copy.newest("dw.orders", "day", None).date() == (NOW - timedelta(days=1)).date()
    for column, text in (("nothing", "no column"), ("note", "does not hold times")):
        with pytest.raises(sources.CannotRead, match=text):
            copy.newest("dw.orders", column, None)
    with pytest.raises(sources.CannotRead, match="does not exist"):
        copy.newest("dw.other", "updated_at", None)


def test_only_new_files_of_the_lake_count_for_empty_values(lake):
    copy, add = lake
    add(1000, NOW)
    first = copy.content("dw.orders", None)
    assert first.rows == 1000 and first.sample.rows == 1000 and first.sample.empty["email"] == 0
    add(200, NOW, email=None)
    copy.open = {}
    second = copy.content("dw.orders", first.sample.mark)
    assert second.rows == 1200 and second.sample.rows == 200 and second.sample.empty["email"] == 100


OURS = {"catalog_type": "nessie", "nessie_uri": "http://nessie:19120/iceberg/", "warehouse": "lake"}


@pytest.fixture
def our_lake(lake, monkeypatch):
    """The same lake as one in our own storage: a stand-in for lakeops hands out its files. Gives the questions it got."""
    import httpx

    from app.config import settings
    from app.utils import iceberg_catalog
    for name, value in (("CATALOG_URI", OURS["nessie_uri"]), ("LAKE_KEYS", True), ("LAKEOPS_URL", "http://lakeops:8187/"), ("WORKER_SHARED_SECRET", "word")):
        monkeypatch.setattr(settings, name, value)
    monkeypatch.setattr(iceberg_catalog, "load_catalog", lambda _: lake[0].catalog)
    asked = []

    def post(url, json, headers, timeout):
        asked.append((url, json, headers))
        return httpx.Response(200, content=open(json["file"].removeprefix("file://"), "rb").read())
    monkeypatch.setattr(httpx, "post", post)
    return lake[1], asked


def our_destination(make_connector, make_destination, **more):
    return make_destination(make_connector("destination", "iceberg"), connection_config={**OURS, **more})


def test_a_copy_in_our_own_storage_is_read_through_lakeops(our_lake, make_connector, make_destination):
    add, asked = our_lake
    add(10, NOW)
    dest = our_destination(make_connector, make_destination)
    with copies.open_copy(dest) as copy:
        assert copy.newest("dw.orders", "updated_at", NOW) == NOW
        assert copy.content("dw.orders", None).rows == 10
        assert [r["email"] for r in copy.rows("dw.orders", 3)] == ["a"] * 3
        with pytest.raises(PermissionError):
            copy.open["dw.orders"].io.delete("file:///x")
    assert asked and all(url == "http://lakeops:8187/v1/lake/file" and headers == {"X-Worker-Token": "word"} for url, _, headers in asked)
    assert {(q["destination_id"], q["table"]) for _, q, _ in asked} == {(str(dest.destination_id), "dw.orders")}


def test_a_copy_with_keys_of_its_own_is_read_directly(our_lake, make_connector, make_destination):
    add, asked = our_lake
    add(10, NOW)
    with copies.open_copy(our_destination(make_connector, make_destination, aws_access_key_id="k", aws_secret_access_key="s")) as copy:
        assert copy.content("dw.orders", None).rows == 10
    assert not asked


@pytest.mark.parametrize("answer, text", [
    ((403, {"error": "The table names files outside its own folder, so they are not read."}), "outside its own folder"),
    ((500, "<html>"), "could not read the copy .status 500"), ((502, ["x"]), "status 502"), (None, "did not answer"), ("off", "switched off")])
def test_why_lakeops_gave_nothing(our_lake, make_connector, make_destination, monkeypatch, answer, text):
    import httpx

    from app.config import settings

    def post(*_, **__):
        if answer is None:
            raise httpx.ConnectError("lakeops:8187 refused")
        return httpx.Response(answer[0], **({"text": answer[1]} if isinstance(answer[1], str) else {"json": answer[1]}))
    monkeypatch.setattr(httpx, "post", post)
    if answer == "off":
        monkeypatch.setattr(settings, "LAKEOPS_URL", "")
    our_lake[0](1, NOW)
    with copies.open_copy(our_destination(make_connector, make_destination)) as copy, pytest.raises(sources.CannotRead, match=text) as said:
        copy.content("dw.orders", None)
    assert "8187" not in str(said.value)


def test_the_reason_is_named_when_the_text_is_ours():
    from app.services.platform.upkeep_catalogs import Unsupported
    from app.utils.public_http import BlockedAddress
    assert rounds._plain(BlockedAddress("The destination has no keys"), "The copy") == "The destination has no keys"
    assert rounds._plain(Unsupported("auth_mode is not supported"), "The copy") == "auth_mode is not supported"
    inside = ValueError("host=db password=secret")
    inside.__cause__ = BlockedAddress("not allowed")
    assert rounds._plain(inside, "The copy") == "not allowed"
    said = rounds._plain(ValueError("host=db password=secret"), "The copy")
    assert "secret" not in said and "ValueError" in said


def test_other_destinations_are_not_guessed_at(make_connector, make_destination):
    dest = make_destination(make_connector("destination", "snowflake"))
    with pytest.raises(sources.CannotRead, match="cannot look into the copy yet"):
        with copies.open_copy(dest):
            pass




def choose_columns(db, conn, columns, emptied=()):
    """What leaving columns out leaves behind: the choice on the table and what the worker was told."""
    from app.models.connection import Stream
    from app.models.capture_choices import CaptureColumns
    stream = db.query(Stream).filter_by(connection_id=conn.connection_id).one()
    stream.selected_columns = columns
    db.add(CaptureColumns(stream_id=stream.stream_id, columns=columns, renames={},
                          emptied=[{"name": name, "type": "text", "nullable": True} for name in emptied]))
    db.commit()


def test_a_column_that_was_left_out_is_not_called_empty(server, pair, db_session):
    cur = server[0]
    look(db_session, pair)
    choose_columns(db_session, pair, ["id", "updated_at"], emptied=["email"])
    cur.execute("UPDATE watch_to.orders SET email = NULL; ANALYZE watch_to.orders")
    assert look(db_session, pair).emptier == {}


def test_the_time_column_is_one_that_is_copied(server, pair, db_session):
    cur = server[0]
    cur.execute("ALTER TABLE watch_from.orders ADD created_at timestamptz DEFAULT now() - interval '3 days'")
    cur.execute("ALTER TABLE watch_to.orders ADD created_at timestamptz DEFAULT now() - interval '3 days'; "
                "ALTER TABLE watch_to.orders DROP updated_at; ANALYZE watch_to.orders")
    choose_columns(db_session, pair, ["id", "email", "created_at"])
    check = look(db_session, pair)
    assert (check.time_column, check.fresh_problem) == ("created_at", None)
    db_session.add(TableLimit(connection_id=pair.connection_id, source_table="watch_from.orders", time_column="updated_at"))
    db_session.commit()
    assert "left out of the copy" in look(db_session, pair).fresh_problem
