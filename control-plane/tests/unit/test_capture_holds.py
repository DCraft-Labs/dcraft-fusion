"""Changes of a table: which ones wait for a person, what happens after the decision, and columns that only got a new name."""
import pytest
from sqlalchemy import text

from app.services import schema_watch
from app.services.platform import capture_holds as holds, capture_renames, schema_statements
from capture_db import needs_db, world  # noqa: F401 - world is a fixture

INT, LONG, TEXT = {"type": "int"}, {"type": "long"}, {"type": "string"}


def columns(**kinds):
    return [{"name": n, "nullable": n != "id", "precision": None, "scale": None, **k} for n, k in kinds.items()]


def register(world, connection, keys=("id",), **kinds):
    return world.http.post("/internal/table-schemas", json={"connection_id": str(connection), "source_schema": "app", "source_table": "people",
                                                            "columns": columns(**kinds), "primary_keys": list(keys)})


def follow(world, connection, on_breaking_change):
    assert world.http.put(f"/capture/connections/{connection}/mode", json={"copy_mode": "follow", "on_breaking_change": on_breaking_change}).status_code == 200


def waiting(world, connection):
    return world.http.get(f"/capture/connections/{connection}/holds").json()


@pytest.fixture
def held(world):
    """A connection that waits because the column mail is gone."""
    source = world.source()
    conn, stream = world.connection(source, world.destination())
    follow(world, conn, "hold")
    assert register(world, conn, id=INT, mail=TEXT).status_code == 200
    answer = register(world, conn, id=INT)
    assert answer.status_code == 423, answer.text
    return source, conn, stream, answer.json()["detail"]


@needs_db
def test_a_connection_goes_on_after_every_change_unless_it_was_told_to_wait(world):
    conn, _ = world.connection(world.source(), world.destination())
    assert [register(world, conn, **c).status_code for c in ({"id": INT, "mail": TEXT}, {"id": TEXT})] == [200, 200]
    assert waiting(world, conn) == []


@needs_db
def test_it_waits_until_somebody_decides(world, held):
    source, conn, _, reason = held
    assert "app.people changed: The column mail does not exist any more." in reason and "'Load again'" in reason
    assert register(world, conn, id=INT).status_code == 423, "asking again changes nothing"
    assert register(world, conn, id=INT, mail=TEXT).status_code == 200, "a list that was used before is never held"
    (hold,) = waiting(world, conn)
    assert hold["table"] == "app.people" and [c["kind"] for c in hold["changes"]] == ["removed"]
    before = world.assigned(source)["decided"]
    world.http.post(f"/internal/sources/{source}/capture-status", json={"status": "stopped", "reason": reason})
    done = world.http.post(f"/capture/connections/{conn}/holds/{hold['hold_id']}", json={"decision": "continue"})
    assert done.status_code == 200, done.text
    alert = world.db.execute(text("SELECT message, resolved FROM alerts WHERE connection_id = :c"), {"c": conn}).one()
    assert "has decided" in alert.message and not alert.resolved, "it is open until the worker reads again, but asks no more"
    assert world.assigned(source)["decided"] != before, "the worker sees the decision and begins again"
    assert register(world, conn, id=INT).status_code == 200 and waiting(world, conn) == []
    assert world.assigned(source)["table_reloads"] == []
    assert world.http.post(f"/capture/connections/{conn}/holds/{hold['hold_id']}", json={"decision": "continue"}).status_code == 404


@needs_db
def test_the_other_decision_loads_the_table_again(world, held):
    source, conn, stream, _ = held
    (hold,) = waiting(world, conn)
    assert world.http.post(f"/capture/connections/{conn}/holds/{hold['hold_id']}", json={"decision": "reload"}).status_code == 200
    assert [r["table_name"] for r in world.assigned(source)["table_reloads"]] == ["people"]
    assert register(world, conn, id=INT).status_code == 200
    assert world.all("SELECT status, decided_by FROM capture_holds WHERE stream_id = :s", s=stream) == [("reloaded", world.user.user_id)]


@needs_db
def test_the_setting_to_go_on_releases_what_waits(world, held):
    source, conn, _, _ = held
    before = world.assigned(source)["decided"]
    follow(world, conn, "continue")
    assert waiting(world, conn) == [] and world.assigned(source)["decided"] != before
    assert register(world, conn, id=INT).status_code == 200


@needs_db
def test_a_column_that_comes_back_ends_the_wait(world, held):
    _, conn, _, _ = held
    assert register(world, conn, id=INT, mail=TEXT, phone=TEXT).status_code == 200
    assert waiting(world, conn) == []


@needs_db
def test_leaving_a_column_out_is_no_change_of_the_source(world):
    conn, stream = world.connection(world.source(), world.destination())
    follow(world, conn, "hold")
    register(world, conn, id=INT, mail=TEXT)
    assert world.change(conn, stream, selected_columns=["id", "created"], column_mapping={"created": "since"}).status_code == 200
    choice = world.routes(world.all("SELECT source_id FROM connections WHERE connection_id = :c", c=conn)[0][0], leaves_columns_out="true").json()
    assert "mail" in str(choice), "it is still in the list, as null"
    assert register(world, conn, id=INT, since=TEXT, mail=TEXT).status_code == 200


@needs_db
def test_a_contract_is_asked_whatever_the_setting_is(world, monkeypatch):
    asked = []

    def breaks(_db, connection, stream, new, keys):
        asked.append((connection.connection_id, stream.stream_id, [c["name"] for c in new], keys))
        return ["The contract needs the column mail."] if len(new) == 1 else []

    monkeypatch.setattr(holds, "breaks", breaks)
    conn, stream = world.connection(world.source(), world.destination())
    assert register(world, conn, id=INT, mail=TEXT).status_code == 200 and asked == [(conn, stream, ["id", "mail"], ["id"])]
    answer = register(world, conn, id=INT)
    assert answer.status_code == 423 and "The contract needs the column mail." in answer.json()["detail"]
    follow(world, conn, "continue")
    (hold,) = waiting(world, conn)
    assert hold["changes"] == [{"kind": "contract", "text": "The contract needs the column mail."}], "the setting does not decide about contracts"
    world.http.post(f"/capture/connections/{conn}/holds/{hold['hold_id']}", json={"decision": "continue"})
    count = len(asked)
    assert register(world, conn, id=INT).status_code == 200 and len(asked) == count, "decided once, not asked again"


# --- renamed columns ---------------------------------------------------------------------------------

def numbers(world, source, **ids):
    return world.http.post(f"/internal/sources/{source}/table-columns", json={"tables": [{"schema_name": "app", "table_name": "people", "column_ids": ids}]})


def events(world, source):
    return world.all("SELECT change_type, is_breaking, schema_diff FROM schema_change_events WHERE source_id = :s ORDER BY detected_at, change_type", s=source)


@needs_db
def test_a_new_name_is_recognised_by_the_number_of_the_column(world):
    source = world.source("postgres")
    conn, stream = world.connection(source, world.destination())
    world.change(conn, stream, selected_columns=["id", "mail"])
    follow(world, conn, "hold")
    assert numbers(world, source, id=1, mail=2).json() == {"renamed": 0}
    register(world, conn, id=INT, mail=TEXT)
    assert numbers(world, source, id=1, email=2, extra=3).json() == {"renamed": 1}
    assert numbers(world, source, id=1, email=2, extra=3).json() == {"renamed": 0}
    name = world.all("SELECT connection_name FROM connections")[0][0]
    assert events(world, source) == [("column_renamed", True, {"renamed": {"from": "mail", "to": "email"}, "not_copied_by": [name]})]
    answer = register(world, conn, id=INT, email=TEXT)
    assert answer.status_code == 423 and "The column mail is called email now." in answer.json()["detail"]


@needs_db
def test_a_new_name_from_the_statement_in_the_log(world):
    source = world.source()
    report = {"source_id": str(source), "schema_name": "app", "table_name": "people", "ddl_query": "ALTER …", "renamed": [["mail", "email"]]}
    for _ in range(2):  # the log is read again after a restart
        assert world.http.post("/internal/report-ddl-change", json=report).status_code == 200
    assert [e[0] for e in events(world, source)].count("column_renamed") == 1
    assert world.all("SELECT count(*) FROM capture_table_columns WHERE look_wanted_at IS NOT NULL") == [(1,)]


@pytest.mark.parametrize("statement", [
    "ALTER TABLE orders DROP COLUMN total", "alter table `shop`.`orders` drop `total`, add b int", "ALTER TABLE t ADD a INT, DROP IF EXISTS b",
    "ALTER TABLE t MODIFY a BIGINT", "ALTER TABLE t CHANGE a b INT", "ALTER TABLE t RENAME COLUMN a TO b", "ALTER TABLE t RENAME TO u",
    "RENAME TABLE a TO b", "DROP TABLE IF EXISTS t", "/*!40000 ALTER TABLE t DROP a */", "ALTER TABLE t DROP PRIMARY KEY, ADD PRIMARY KEY (b)",
    "ALTER TABLE t ALTER COLUMN a TYPE bigint",
])
def test_statements_that_break_a_reader(statement):
    assert schema_statements.breaks(statement)


@pytest.mark.parametrize("statement", [
    "ALTER TABLE orders ADD COLUMN phone VARCHAR(20) COMMENT 'drop column a'", "ALTER TABLE t ADD INDEX i (a), DROP INDEX j", "ALTER TABLE t DROP FOREIGN KEY f",
    "CREATE TABLE t (id INT PRIMARY KEY)", "ALTER TABLE t ALTER a DROP DEFAULT", "ALTER TABLE t RENAME INDEX a TO b", "ALTER TABLE t ADD changed INT -- drop a",
    "ALTER TABLE t DROP PARTITION p1", "ALTER TABLE t ENGINE=InnoDB",
])
def test_statements_that_break_nobody(statement):
    assert not schema_statements.breaks(statement)


@needs_db
def test_a_report_says_whether_the_change_breaks_a_reader(world):
    source = world.source()
    report = {"source_id": str(source), "schema_name": "app", "table_name": "people"}
    for more in ({"ddl_query": "ALTER TABLE people DROP mail"}, {"ddl_query": "ALTER TABLE people ADD phone TEXT"},
                 {"ddl_query": "-- the table now has the columns: id", "breaking": True}):
        assert world.http.post("/internal/report-ddl-change", json={**report, **more}).status_code == 200
    assert [e[1] for e in events(world, source)] == [True, False, True]


@needs_db
def test_the_watch_looks_soon_and_does_not_report_a_rename_twice(world, monkeypatch):
    source = world.source()
    world.db.execute(text("UPDATE sources SET last_discovery_at = now() - interval '2 minutes'"))
    world.db.commit()
    looked = []

    def discover(**_):
        looked.append(1)
        found = [{"column_name": c, "data_type": "text"} for c in ("id", "email", "national_id", "created", "phone")]
        return {"schemas": [{"schema_name": "app", "tables": [{"table_name": "people", "columns": found}, {"table_name": "orders", "columns": [
            {"column_name": c, "data_type": "text"} for c in ("id", "mail", "national_id", "created")]}]}]}

    monkeypatch.setattr("app.api.sources._discover_database_schemas", discover)
    monkeypatch.setattr("app.api.sources._decrypt_password", lambda _: "")
    monkeypatch.setattr("app.database.SessionLocal", world.maker)
    schema_watch.check_due()
    assert not looked, "the daily look is not due"
    world.http.post("/internal/report-ddl-change", json={"source_id": str(source), "schema_name": "app", "table_name": "people", "ddl_query": "x", "renamed": [["mail", "email"]]})
    schema_watch.check_due()
    schema_watch.check_due()
    assert len(looked) == 1
    kinds = {e[0]: e[2] for e in events(world, source)}
    assert set(kinds) == {"column_renamed", "column_added", "ddl_detected"} and kinds["column_added"] == {"added": ["phone"], "not_copied_by": []}


def test_names_that_changed_more_than_once():
    renames = [{"from": a, "to": b, "at": f"2026-01-0{i + 1}T00:00:00+00:00"} for i, (a, b) in enumerate([("a", "b"), ("b", "c"), ("x", "y"), ("y", "x")])]
    assert capture_renames.newest(renames, None) == {"a": "c"}


def test_what_breaks_a_reader():
    from types import SimpleNamespace as Row

    money = {"type": "decimal"}
    before = Row(columns=columns(id=INT, a=INT, b=TEXT, c=INT, d={**money, "precision": 10, "scale": 2}, e={**money, "precision": 10, "scale": 2}), primary_keys=["id"])
    now = columns(id=INT, a=LONG, b2=TEXT, c=TEXT, d={**money, "precision": 12, "scale": 2}, e={**money, "precision": 12, "scale": 4}, f=TEXT)
    found = holds.compare(before, now, ["id"], {"b": "b2"}, own_keys=True)
    assert [(c["kind"], c["text"]) for c in found] == [("renamed", "The column b is called b2 now."), ("type", "The column c changed its type from int to string.")]
    assert [c["kind"] for c in holds.compare(before, before.columns, ["a"], {}, own_keys=True)] == ["key"]
    assert holds.compare(before, before.columns, ["a"], {}, own_keys=False) == []
    assert holds.compare(before, columns(key=INT, **{c["name"]: c for c in before.columns[1:]}), ["key"], {"id": "key"}, own_keys=True)[0]["kind"] == "renamed"
