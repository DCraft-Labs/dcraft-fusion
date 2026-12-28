"""Erased people stay out of PostgreSQL destinations."""
import hashlib
import hmac
import json
import os
import pathlib
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
from postgres_people import CannotKeepOut, ErasedPeople, person_texts  # noqa: E402

import person_spelling  # noqa: E402

SPELLINGS = pathlib.Path(__file__).resolve().parents[2] / "platform-go/internal/person/testdata/spellings.json"
KEY = "k" * 32
MESSAGE = {"dest_schema": "Sales", "dest_table": "People", "primary_keys": ["id"]}
COLUMNS = {"id": "bigint", "Mail": "text", "readers": "jsonb", "owner": "jsonb", "owner.mail": "text"}


def h(text):
    return hmac.new(KEY.encode(), text.encode(), hashlib.sha256).hexdigest()


class Plane:
    def __init__(self, field="mail", people=("ada@x.io",)):
        self.now, self.down, self.asked, self.told = 0.0, False, 0, []
        self.answer = {"valid_for_seconds": 150, "tables": {"sales.people": {"person_field": field, "people": [h(p) for p in people]}}}

    def get(self, path):
        assert path.startswith("/privacy/suppressed?connection_id=c1&reader=postgres%2F")
        self.asked += 1
        if self.down:
            raise ConnectionError("ada@x.io")
        return self.answer

    def post(self, path, body):
        self.told.append((path, body))

    def people(self):
        return ErasedPeople(self, "c1", lambda: self.now)


@pytest.fixture(autouse=True)
def key(monkeypatch):
    monkeypatch.setenv("PERSON_HASH_KEY", KEY)


def test_rows_of_erased_people_become_deletes():
    plane = Plane()
    rows = {("1",): {"id": 1, "Mail": "\u00a0ADA@x.io\n"}, ("2",): {"id": 2, "Mail": "bob@x.io"}, ("3",): None, ("4",): {"id": 4}, ("5",): {"id": 5, "Mail": None}}
    out = plane.people().keep_out(MESSAGE, rows, COLUMNS)
    assert out == {**rows, ("1",): None} and rows[("1",)] is not None
    assert plane.told == [("/privacy/held", {"connection_id": "c1", "held": [{"table_ref": "sales.people", "person_hash": h("ada@x.io"), "count": 1}]})]


def test_other_tables_are_not_touched():
    plane = Plane()
    rows = {("1",): {"mail": "ada@x.io"}}
    assert plane.people().keep_out({**MESSAGE, "dest_table": "Other"}, rows, COLUMNS) is rows and not plane.told


@pytest.mark.parametrize("value, text", [(7, "7"), (7.0, "7"), (7.5, "7.5"), (1e15, "1000000000000000"), ("7.0", "7.0"), (" X ", "x"), (True, "true"),
                                         (float("nan"), "nan"), (None, None), ({"a": 1}, None)])
def test_person_text(value, text):
    assert person_texts(value)[:1] == ([] if text is None else [text])


TYPES = {"string": "text", "binary": "bytea", "decimal": "numeric(38,2)", "long": "bigint", "double": "double precision"}


@pytest.mark.parametrize("case", json.loads(SPELLINGS.read_text()), ids=lambda c: c["why"])
def test_every_spelling_is_kept_out(case):
    """The table is shared with everything else that recognises a person."""
    plane = Plane(people=[person_spelling.normalize(case["person"])])
    out = plane.people().keep_out(MESSAGE, {("1",): {"mail": case["value"]}}, {"id": "bigint", "mail": TYPES[case["type"]]})
    assert (out[("1",)] is None) == case["same"]


def test_lists_and_nested_columns():
    one = Plane(field="readers").people().keep_out(MESSAGE, {("1",): {"readers": ["Ada@x.io", "bob"]}, ("2",): {"readers": '["ada@x.io", "bob"]'}}, COLUMNS)
    assert one == {("1",): {"readers": ["bob"]}, ("2",): {"readers": '["bob"]'}}
    nested = Plane(field="owner.mail").people()
    rows = {("1",): {"owner": {"mail": "ada@x.io"}}, ("2",): {"owner": '{"mail": "ada@x.io"}'}, ("3",): {"owner": {"mail": "b"}}, ("4",): {"owner": "text"},
            ("5",): {"owner": [{"mail": "b"}, {"mail": "ada@x.io"}]}, ("6",): {"owner.mail": "ada@x.io"}}
    assert [k for k, r in nested.keep_out(MESSAGE, rows, COLUMNS).items() if r is None] == [("1",), ("2",), ("5",), ("6",)]


def test_a_table_with_encrypted_columns_is_not_written_in_clear():
    """This destination cannot encrypt. The rule may be older than the connection, and nobody has to be erased for it."""
    plane = Plane(people=())
    plane.answer["sealed"] = {"sales.people": {"person": "mail", "columns": ["mail"], "hashed": ["mail"]}}
    people, rows = plane.people(), {("1",): {"mail": "bob@x.io"}}
    with pytest.raises(CannotKeepOut, match="stored encrypted") as stopped:
        people.keep_out(MESSAGE, rows, COLUMNS)
    assert "bob" not in str(stopped.value)
    assert people.keep_out({**MESSAGE, "dest_table": "Other"}, rows, COLUMNS) is rows
    del plane.answer["sealed"]  # switched off again
    plane.now = 11
    assert people.keep_out(MESSAGE, rows, COLUMNS) is rows


def test_nothing_is_written_without_a_valid_list():
    plane = Plane()
    keep = plane.people()
    keep.keep_out(MESSAGE, {}, COLUMNS)
    keep.keep_out(MESSAGE, {}, COLUMNS)
    assert plane.asked == 1
    plane.down, plane.now = True, 60.0
    assert keep.keep_out(MESSAGE, {("1",): {"mail": "ada@x.io"}}, COLUMNS) == {("1",): None}  # the last list is still good
    plane.now = 100.0
    with pytest.raises(CannotKeepOut) as failed:
        keep.keep_out(MESSAGE, {}, COLUMNS)
    assert "ada" not in str(failed.value) and failed.value.__cause__ is None


def test_it_stops_when_people_cannot_be_recognised(monkeypatch):
    with pytest.raises(CannotKeepOut, match="person column"):
        Plane(field=None).people().keep_out(MESSAGE, {}, COLUMNS)
    monkeypatch.setenv("PERSON_HASH_KEY", "short")
    with pytest.raises(CannotKeepOut, match="PERSON_HASH_KEY"):
        Plane().people().keep_out(MESSAGE, {}, COLUMNS)


def test_the_person_is_the_key_or_the_column_is_missing():
    keyed = {**MESSAGE, "primary_keys": ["MAIL"]}
    assert Plane().people().keep_out(keyed, {("ada@x.io",): {"mail": "ada@x.io"}, ("b",): None}, {"mail": "text"}) == {("b",): None}
    with pytest.raises(CannotKeepOut, match="not in the rows"):
        Plane().people().keep_out(MESSAGE, {("1",): {"id": 1}}, {"id": "bigint"})


def test_an_idle_connection_loads_the_list_too():
    plane = Plane()
    people, plane.down = plane.people(), True
    people.look()  # a failure is no reason to stop here
    people.look()
    assert plane.asked == 1
    plane.now, plane.down = 10.0, False
    people.look()
    assert plane.asked == 2
    plane.now = 39.0
    people.look()
    assert plane.asked == 2
    plane.now = 40.0
    people.look()
    assert plane.asked == 3


def test_a_new_table_name_loads_the_list_again():
    """A table that was renamed gets its people before its first row is written, not minutes later."""
    plane, rows = Plane(), {("1",): {"id": 1, "Mail": "ada@x.io"}}
    old = plane.answer["tables"]["sales.people"]
    plane.answer["writes"] = ["sales.people"]
    people = plane.people()
    people.keep_out(MESSAGE, rows, COLUMNS)
    plane.answer = {"valid_for_seconds": 150, "writes": ["sales.new"], "tables": {"sales.people": old, "sales.new": old}}
    assert people.keep_out({**MESSAGE, "dest_table": "New"}, rows, COLUMNS) == {("1",): None} and plane.asked == 2
    for _ in range(2):
        assert people.keep_out({**MESSAGE, "dest_table": "Unknown"}, rows, COLUMNS) is rows
    assert plane.asked == 3
