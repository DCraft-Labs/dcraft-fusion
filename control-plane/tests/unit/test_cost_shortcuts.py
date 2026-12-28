"""Queries answered without Trino: counting, and when a query may move to DuckDB."""
from sqlalchemy import text

from cost_db import needs_db, world  # noqa: F401 - world is a fixture

pytestmark = needs_db
COLUMNS = [{"name": "v", "type": "bigint"}]


def send(w, problem=None, bank_id=None, **row):
    rows = [{"fingerprint": "f1", "sql_shape": "select v from lake.t where a = ?", **row}] if row else []
    got = w.http.post("/internal/cost/shortcuts", json={"bank_id": bank_id, "rows": rows, "problem": problem})
    assert got.status_code == 200, got.text
    return got.json()["approved"]


def earlier(w, days):
    w.db.rollback()
    w.db.execute(text("UPDATE cost_moves SET first_same_at = first_same_at - make_interval(days => :d)"), {"d": days})
    w.db.commit()


def test_a_query_moves_only_after_a_week_with_the_same_results(world):
    world.module()
    assert send(world, runs=9, could_move=9, same=4, result_columns=COLUMNS) == {}
    earlier(world, 8)
    assert send(world, runs=1) == {}, "four comparisons are not enough"
    assert send(world, same=1, result_columns=COLUMNS) == {"f1": COLUMNS}
    earlier(world, -8)
    assert send(world) == {}, "a week is needed"
    earlier(world, 8)
    assert send(world) == {"f1": COLUMNS}
    assert send(world, different=1, difference="column 1 has other values") == {}
    [alert] = world.alerts()
    assert "column 1 has other values" in alert.message and "select v from lake.t where a = ?" in alert.message
    assert send(world, same=50, result_columns=COLUMNS) == {}, "one difference is enough"
    [query] = world.http.get("/cost/shortcuts").json()["queries"]
    assert (query["runs"], query["same"], query["different"], query["ready"]) == (10, 55, 1, False)

    assert world.http.post("/cost/shortcuts/f1/watch-again").status_code == 204
    assert world.http.post("/cost/shortcuts/nobody/watch-again").status_code == 404
    assert world.alerts() == [] and [e.body for e in world.evidence() if e.kind == "cost_shortcut_change"] == ['{"action":"watch again"}']
    assert send(world, same=5, result_columns=COLUMNS) == {}, "the week starts again"


def test_other_columns_start_the_week_again(world):
    world.module()
    send(world, same=9, result_columns=COLUMNS)
    earlier(world, 8)
    assert send(world, same=1, result_columns=[{"name": "v", "type": "double"}]) == {}
    [query] = world.http.get("/cost/shortcuts").json()["queries"]
    assert query["same"] == 1


def test_a_problem_is_an_alert_until_it_is_solved(world):
    world.module()
    assert world.http.get("/cost/shortcuts").json()["seen_at"] is None
    send(world, problem="DuckDB does not answer")
    send(world)  # nothing new
    [alert] = world.alerts()
    assert alert.message.startswith("DuckDB does not answer.")
    got = world.http.get("/cost/shortcuts").json()
    assert got["problem"] == "DuckDB does not answer" and got["seen_at"]
    send(world, problem="")
    assert world.alerts() == [] and world.http.get("/cost/shortcuts").json()["problem"] == ""
    assert world.http.get("/cost/shortcuts").json()["running"] is True


def test_savings_are_added_up_per_customer(world):
    world.module()
    for _ in range(2):
        send(world, runs=3, reused=2, saved_usd=1.5)
    send(world, bank_id="11111111-1111-1111-1111-111111111111", runs=7, reused=7, saved_usd=99)
    got = world.http.get("/cost/shortcuts").json()
    assert (got["runs"], got["reused"], got["saved_usd"], len(got["queries"])) == (6, 4, 3.0, 1)
