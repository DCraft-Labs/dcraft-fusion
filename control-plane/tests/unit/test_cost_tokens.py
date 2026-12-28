"""Tokens of language models: stored per policyd copy, reported per model, caller and team."""
from datetime import datetime, timezone

from cost_db import needs_db, world  # noqa: F401 - world is a fixture

pytestmark = needs_db
TODAY = datetime.now(timezone.utc).date().isoformat()


def row(caller, person="", model="gpt-x", usd=1.0, **more):
    return {"day": TODAY, "model": model, "caller": caller, "person": person, "calls": 1, "input_tokens": 1000, "cached_tokens": 400,
            "output_tokens": 50, "usd": usd, "unpriced": 0, **more}


def send(w, *rows, instance="a", bank_id=None):
    got = w.http.post("/internal/cost/tokens", json={"bank_id": bank_id, "instance": instance, "rows": list(rows)})
    assert got.status_code == 204, got.text


def test_totals_of_copies_are_added_and_a_second_send_changes_nothing(world):
    world.module()
    send(world, row("agent:bot"))
    send(world, row("agent:bot", usd=2.0, calls=2))  # the same copy again, with its newer total
    send(world, row("agent:bot", usd=3.0), instance="b")
    [model] = world.http.get("/cost/tokens").json()["models"]
    assert (model["model"], model["usd"], model["calls"], model["input_tokens"]) == ("gpt-x", 5.0, 3, 2000)


def test_a_call_for_a_person_counts_once_in_a_team(world):
    world.module()
    ana = world.person("cost-ana")
    send(world, row("agent:bot", ana, usd=4.0), row(ana, usd=1.0), row("agent:other", usd=8.0))
    for name, members, usd in (("both", ["cost-ana", "agent:bot"], 5.0), ("mail", ["cost-ana@example.com"], 5.0), ("bot", ["agent:bot"], 4.0),
                               ("all", ["*"], 13.0), ("role", ["role:x"], 0.0)):
        got = world.http.post("/cost/teams", json={"name": name, "members": members})
        assert got.status_code == 201 and got.json()["today_usd"] == usd, name
    report = world.http.get("/cost/tokens").json()
    assert {t["team"]: t["usd"] for t in report["teams"]} == {"all": 13.0, "both": 5.0, "bot": 4.0, "mail": 5.0}
    assert {(c["caller"], c["person"]) for c in report["callers"]} == {("agent:bot", "cost-ana"), ("cost-ana", None), ("agent:other", None)}


def test_a_team_counts_what_its_people_spend_at_the_sql_gateway(world):
    from app.models.platform import CostSpend

    world.module()
    ana = world.person("cost-ana")
    for engine, usd in (("trino", 3.0), ("model:gpt-x", 9.0)):  # the second one is in cost_tokens as well
        world.db.add(CostSpend(day=datetime.now(timezone.utc).date(), subject=ana, engine=engine, instance="a", usd=usd))
    world.db.commit()
    assert world.http.post("/cost/teams", json={"name": "BI", "members": ["COST-ana"]}).json()["today_usd"] == 3.0
    assert world.http.get("/cost/summary").json()["gateway"]["estimated_usd"] == 3.0


def test_another_customer_is_not_shown(world):
    world.module()
    send(world, row("agent:bot"), bank_id="11111111-1111-1111-1111-111111111111")
    assert world.http.get("/cost/tokens").json() == {"models": [], "callers": [], "teams": []}
