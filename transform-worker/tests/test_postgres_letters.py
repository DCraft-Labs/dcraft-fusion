"""Refused changes of a PostgreSQL destination are sent again, and never replace something newer."""
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(__file__))

import postgres_table
from test_postgres_reload import Bench, Killed, Plan, b, real  # noqa: F401


def test_a_reason_holds_no_values():
    class Refused(postgres_table.psycopg2.DataError):
        diag = type("D", (), {"message_primary": 'invalid input syntax for type integer: "Ann\nSmith"'})

    assert postgres_table.refusal(Refused()) == "invalid input syntax for type integer: a value"


def refuse(b, ids):  # noqa: F811
    """These rows cannot be stored until allow is called."""
    for t in ("t", "u"):
        b.sql(f'ALTER TABLE "re load".{t} ADD CONSTRAINT no CHECK (id NOT IN ({ids}))')


def allow(b):  # noqa: F811
    for t in ("t", "u"):
        b.sql(f'ALTER TABLE "re load".{t} DROP CONSTRAINT IF EXISTS no')


def letters(b):  # noqa: F811
    return [i for i, _ in b.r.xrange("fusion:connect:dead:c")]


def start(b):  # noqa: F811
    b.send("live t 1 1", "live u 1 1")
    b.work()
    refuse(b, "5")


@real
def test_sent_again(b):  # noqa: F811
    start(b)
    b.send("live t 1 4 5 6", "live u 1 5")
    b.work()
    assert b.rows() == "t/1 t/4 t/6 u/1" and b.cp.alerts == ["sink_dead_letter"] * 2
    first, other = letters(b)
    message = json.loads(b.r.xrange("fusion:connect:dead:c", first, first)[0][1]["task"])
    assert [e["pk"]["id"] for e in message["events"]] == [5]
    b.send(f"replay {first}")
    b.work()
    assert b.rows() == "t/1 t/4 t/6 u/1" and len(letters(b)) == 2 and first not in letters(b)
    again = letters(b)[1]
    allow(b)
    b.send(f"replay {again}", f"replay {again}", f"replay {first}", f"replay {other}")
    b.work()
    assert b.rows() == "t/1 t/4 t/5 t/6 u/1 u/5" and letters(b) == [] and b.r.keys("fusion:connect:waiting:*") == []


@real
@pytest.mark.parametrize("later, want", [
    ([], "t/1 t/5 u/1"),
    (["live t 1 6", "live u 1 -5"], "t/1 t/5 t/6 u/1"),
    (["live t 1 -5"], "t/1 u/1"),
    (["live t 1 5", "live t 1 -5"], "t/1 u/1"),
    (["empty t 1 9"], "u/1"),
    (["again t 2", "load t 2 1", "complete 2"], "t/1 u/1"),
    (["again t 2", "load t 2 1 5", "live t 2 -5", "complete 2"], "t/1 u/1"),
])
def test_nothing_newer_is_replaced(b, later, want):  # noqa: F811
    start(b)
    b.send("live t 1 5")
    b.work()
    (letter,) = letters(b)
    allow(b)
    b.send(*later, f"replay {letter}")
    b.work()
    assert b.rows() == want and letters(b) == [] and b.r.keys("fusion:connect:waiting:*") == []


@real
def test_sent_again_in_the_middle_of_a_reload(b):  # noqa: F811
    """The letter is older than the reload, which did not bring its row: the source has it no more."""
    start(b)
    b.send("live t 1 5")
    b.work()
    (letter,) = letters(b)
    allow(b)
    b.send("again t 2", "load t 2 1", f"replay {letter}")
    b.work()
    assert b.rows() == "t/1 t/5 u/1"
    b.send("complete 2")
    b.work()
    assert b.rows() == "t/1 u/1"


@real
def test_killed_while_letters_are_sent_again(b):  # noqa: F811
    killed, at = True, 0
    while killed:
        at, killed = at + 1, False
        b.empty()
        start(b)
        b.send("live t 1 5", "live u 1 5")
        b.work()
        one, two = letters(b)
        allow(b)
        b.send(f"replay {one}", "live t 1 -5 7", f"replay {two}")
        try:
            b.work(Plan(at, at % 2 == 0))
        except Killed:
            killed = True
            b.work()
        assert b.rows() == "t/1 t/7 u/1 u/5" and letters(b) == [], f"killed at {at}"
    assert at > 10


@real
def test_changes_are_counted_only_while_somebody_wants_it(b):  # noqa: F811
    start(b)
    assert b.r.keys("fusion:usage:*") == []
    b.r.set("fusion:usage:on", 1)
    b.send("live t 1 4 5 6")  # 5 is refused
    b.work()
    assert list(b.r.hgetall("fusion:usage:c").values()) == ["2"] and b.r.ttl("fusion:usage:c") > 39 * 86400
    b.r.delete("fusion:usage:on")
