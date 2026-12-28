"""Leaving columns out and renaming them: accepted only where the workers do it, and told to them completely."""
import pytest

from capture_db import needs_db, world  # noqa: F401 - world is a fixture

pytestmark = needs_db


def refused(answer, *words):
    assert answer.status_code == 422, answer.text
    assert all(w in answer.json()["detail"] for w in words), answer.json()["detail"]


def test_a_choice_reaches_the_worker_and_the_table_is_loaded_again(world):
    source = world.source()
    conn, stream = world.connection(source, world.destination())
    world.registered(conn, "id", "mail", "national_id", "created")
    assert world.routes(source).json()[0]["column_choice"] is None
    assert world.assigned(source)["table_reloads"] == []

    done = world.change(conn, stream, selected_columns=["id", "mail"], column_mapping={"mail": "email"})
    assert done.status_code == 200, done.text
    choice = world.routes(source, leaves_columns_out=True).json()[0]["column_choice"]
    assert choice["columns"] == ["id", "mail"] and choice["renames"] == {"mail": "email"}
    assert sorted((c["name"], c["nullable"]) for c in choice["emptied"]) == [("created", True), ("mail", True), ("national_id", True)]
    asked = world.assigned(source)["table_reloads"]
    assert [(r["connection_id"], r["table_name"], r["key_from"]) for r in asked] == [(str(conn), "people", None)]
    assert world.all("SELECT initial_load_completed FROM connections") == [(False,)]

    world.change(conn, stream, selected_columns=["mail", "id"])  # the same choice
    assert world.assigned(source)["table_reloads"] == asked
    world.registered(conn, "id", "email", "created", "mail", "national_id")
    world.change(conn, stream, selected_columns=None, column_mapping={})
    choice = world.routes(source, leaves_columns_out=True).json()[0]["column_choice"]
    assert choice["columns"] is None and "email" in {c["name"] for c in choice["emptied"]}


def test_an_older_worker_gets_no_route_for_such_a_table(world):
    source = world.source()
    conn, stream = world.connection(source, world.destination())
    world.change(conn, stream, selected_columns=["id"])
    assert world.routes(source).status_code == 409
    assert world.routes(source, leaves_columns_out=True).status_code == 200


@pytest.mark.parametrize("body, words", [
    ({"selected_columns": ["mail"]}, ["id is a key column"]),
    ({"selected_columns": []}, ["at least"]),
    ({"column_mapping": {"id": "nr"}}, ["keeps its name"]),
    ({"selected_columns": ["id", "phone"]}, ["no column called phone"]),
    ({"column_mapping": {"mail": "Created"}}, ["both be called"]),
    ({"column_mapping": {"mail": "_cdc_x"}}, ["cannot be the name"]),
    ({"selected_columns": ["id"], "column_mapping": {"mail": "email"}}, ["not copied"]),
    ({"selected_columns": ["id"], "transform_steps": {"transforms": [{"type": "mask", "column": "mail"}]}}, ["step 1", "mail"]),
    ({"column_mapping": {"mail": "email"}, "transform_steps": {"transforms": [{"type": "mask", "column": "mail"}]}}, ["step 1"]),
    ({"selected_columns": ["id"], "transform_steps": {"transforms": [{"type": "expression", "expression": "upper(mail)"}]}}, ["formula", "mail"]),
])
def test_a_choice_that_would_break_something_is_refused(world, body, words):
    conn, stream = world.connection(world.source(), world.destination())
    refused(world.change(conn, stream, **body), *words)
    assert world.all("SELECT * FROM capture_columns") == []


def test_steps_on_columns_that_earlier_steps_made_are_fine(world):
    conn, stream = world.connection(world.source(), world.destination())
    steps = [{"type": "date_op", "column": "created", "operation": "year"}, {"type": "cast", "column": "created_year", "to_type": "string"}]
    assert world.change(conn, stream, selected_columns=["id", "created"], transform_steps={"transforms": steps}).status_code == 200


@pytest.mark.parametrize("source, destination", [
    ({"kind": "mysql"}, {"kind": "postgres", "snapshot_mode": "inline"}),
    ({"kind": "oracle_old"}, {"kind": "iceberg"}),
])
def test_paths_that_copy_everything_refuse_a_choice(world, source, destination):
    source, destination = world.source(**source), world.destination(**destination)
    conn, stream = world.connection(source, destination)
    refused(world.change(conn, stream, selected_columns=["id"]), "mask step")
    told = world.http.get("/capture/columns/possible", params={"source_id": str(source), "destination_id": str(destination)}).json()
    assert told["possible"] is False and "mask step" in told["reason"]


def test_a_connection_does_not_start_once_its_path_copies_everything(world, monkeypatch):
    from app.config import settings

    conn, stream = world.connection(world.source(), world.destination())
    assert world.change(conn, stream, selected_columns=["id"]).status_code == 200
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "")
    assert world.http.post(f"/connections/{conn}/retry-initial-load").status_code == 409


def test_the_person_key_is_copied_and_tags_follow_a_new_name(world):
    conn, stream = world.connection(world.source(), world.destination())
    assert world.http.put("/platform/table-rules", json={"table_ref": "lake.people", "person_key": "mail"}).status_code == 200
    refused(world.change(conn, stream, selected_columns=["id"]), "which person")
    refused(world.change(conn, stream, column_mapping={"mail": "email"}), "which person")
    world.http.put("/platform/table-rules", json={"table_ref": "lake.people", "person_key": None})
    world.http.put("/platform/tags", json={"table_ref": "lake.people", "column_name": "mail", "tag": "personal", "kind": "email"})
    before = world.all("SELECT count(*) FROM column_tags WHERE column_name = 'mail'")
    assert world.change(conn, stream, column_mapping={"mail": "email"}).status_code == 200
    assert world.all("SELECT count(*) FROM column_tags WHERE column_name = 'email'") == before
    refused(world.http.put("/platform/table-rules", json={"table_ref": "lake.people", "person_key": "mail"}), "does not copy")


def test_the_tags_screen_learns_what_is_missing_on_purpose(world):
    conn, stream = world.connection(world.source(), world.destination())
    ask = lambda: world.http.get("/capture/columns/left-out", params={"table_ref": "Lake.People"}).json()
    assert ask() == []
    world.registered(conn, "id", "mail", "created", "national_id")
    world.change(conn, stream, selected_columns=["id", "created"])
    (found,) = ask()
    assert found["connection_id"] == str(conn)
    assert "mail" in found["columns"] and "id" not in found["columns"] and "mail" in found["emptied"]


def test_the_wizard_learns_which_ways_of_copying_are_possible(world):
    source = world.source()
    ask = lambda to: world.http.get("/capture/modes/possible", params={"source_id": str(source), "destination_id": str(to)}).json()["not_possible"]
    assert ask(world.destination()) == {}
    assert set(ask(world.destination(kind="postgres", snapshot_mode="inline"))) == {"once", "changes"}


def test_choices_of_older_versions_are_shown_as_never_applied(world):
    source = world.source()
    conn, stream = world.connection(source, world.destination(), column_mapping={"mail": "email"})
    assert world.routes(source).json()[0]["column_choice"] is None
    assert world.http.get(f"/capture/connections/{conn}/columns").json()[0]["never_applied"] is True


def test_a_new_connection_and_a_new_table_take_a_choice(world):
    source, destination = world.source(), world.destination()
    table = {"stream_name": "people", "source_table_name": "people", "source_schema_name": "app", "destination_table_name": "people",
             "destination_schema_name": "lake", "primary_keys": ["id"], "selected_columns": ["id", "mail"]}
    made = world.http.post("/connections/", json={"connection_name": "new", "source_id": str(source), "destination_id": str(destination),
                                                  "status": "active", "streams": [table]})
    assert made.status_code == 201, made.text
    assert world.routes(source, leaves_columns_out=True).json()[0]["column_choice"]["columns"] == ["id", "mail"]
    assert world.assigned(source)["table_reloads"] == []
    conn = made.json()["connection_id"]
    more = world.http.post(f"/connections/{conn}/streams", json={**table, "stream_name": "orders", "source_table_name": "orders",
                                                                 "destination_table_name": "orders", "selected_columns": ["mail"]})
    refused(more, "key column")


def test_reloading_tables_and_ranges(world):
    source = world.source()
    conn, stream = world.connection(source, world.destination())
    url = f"/capture/connections/{conn}/reload"
    refused(world.http.post(url, json={"stream_ids": [str(stream)], "key_from": 9, "key_to": 2}), "empty")
    done = world.http.post(url, json={"stream_ids": [str(stream)], "key_from": 2, "key_to": 9})
    assert done.status_code == 202 and "deleted at the source stay" in done.json()["message"]
    asked = world.assigned(source)["table_reloads"][0]
    assert (asked["key_from"], asked["key_to"], asked["tag"]) == (2, 9, done.json()["tag"])

    def report(tag):
        table = {"connection_id": str(conn), "schema_name": "app", "table_name": "people", "status": "completed", "rows": 3, "tag": tag}
        return world.http.post(f"/internal/sources/{source}/first-load", json={"tables": [table]}).json()["streams"]

    assert report(None) == 0  # of the load before
    assert world.all("SELECT initial_load_completed FROM connections") == [(False,)]
    assert report(asked["tag"]) == 1
    assert world.all("SELECT initial_load_completed FROM connections") == [(True,)]


@pytest.mark.parametrize("start", ["resume", "activate", "status"])
def test_a_connection_does_not_start_when_its_path_no_longer_leaves_columns_out(world, monkeypatch, start):
    from app.config import settings

    conn, stream = world.connection(world.source(), world.destination(), status="paused")
    assert world.change(conn, stream, selected_columns=["id"]).status_code == 200
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "")

    def go():
        if start == "status":
            return world.http.patch(f"/connections/{conn}", json={"status": "active"})
        return world.http.post(f"/connections/{conn}/{start}", json={"validate_first": False} if start == "activate" else None)

    answer = go()
    assert answer.status_code == 409 and "leaves columns out" in answer.json()["detail"], answer.text
    assert world.all("SELECT status FROM connections") == [("paused",)]
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mysql")
    assert go().status_code == 200
