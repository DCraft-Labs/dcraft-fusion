"""Changed tools and orders to the model, from the report of the policy service to the decision of a person."""
import httpx

OLD, NEW, THIRD = "a" * 64, "b" * 64, "c" * 64


def seen(world, **body):
    base = str(world.api.base_url).split("/api/")[0]
    out = httpx.post(base + "/api/v1/internal/access/tools", json=body, headers={"X-Worker-Token": "test-secret"})
    assert out.status_code == 200, out.text
    return out.json()["waiting"]


def tool(name, hash_, text="{}", **more):
    return {"tool": name, "hash": hash_, "text": text, **more}


def bundle(world):
    from app.services.platform import policy_bundle

    world.db.rollback()
    return policy_bundle.build(world.db, None)


def alerts(world, kind):
    from app.models.system import Alert

    world.db.rollback()
    return world.db.query(Alert).filter(Alert.alert_type == kind).all()


def test_a_change_waits_for_a_person(world):
    world.module("access", tool_changes="block")
    assert seen(world, definitions=[tool("db/read", OLD, "old words")]) == 0
    assert bundle(world)["tools"] == {"db/read": {"state": "approved", "approved": OLD, "seen": ""}}
    assert seen(world, definitions=[tool("db/read", NEW, "new words")]) == 1
    assert seen(world, definitions=[tool("db/read", NEW, "new words")]) == 0  # the other copy of the policy service
    [row] = world.api.get("/access/tools").json()
    assert (row["state"], row["changed"]) == ("waiting", True)
    one = world.api.get(f"/access/tools/{row['tool_pin_id']}").json()
    assert (one["approved_text"], one["seen_text"]) == ("old words", "new words")
    [alert] = alerts(world, "tool_changed")
    assert alert.severity == "warning" and "cannot use it" in alert.message and not alert.resolved

    url = f"/access/tools/{row['tool_pin_id']}/decision"
    assert seen(world, definitions=[tool("db/read", THIRD, "third")]) == 1
    late = world.api.post(url, json={"decision": "approve", "seen_hash": NEW})
    assert late.status_code == 409 and "changed again" in late.json()["detail"]
    assert world.api.post(url, json={"decision": "refuse", "seen_hash": THIRD}).json()["state"] == "refused"
    assert bundle(world)["tools"]["db/read"] == {"state": "refused", "approved": OLD, "seen": THIRD}
    assert world.api.post(url, json={"decision": "approve", "seen_hash": THIRD}).json()["approved_text"] == "third"
    assert bundle(world)["tools"]["db/read"] == {"state": "approved", "approved": THIRD, "seen": ""}
    assert all(a.resolved for a in alerts(world, "tool_changed"))
    assert world.api.delete(f"/access/tools/{row['tool_pin_id']}").status_code == 204 and bundle(world)["tools"] == {}


def test_orders_to_the_model(world):
    world.module("access", tool_changes="watch", tool_answers="block")
    bad = tool("web/add", OLD, "x", suspicious=True, rules=["secrecy"], why="it asks to keep something from the person", passage="do not tell")
    assert seen(world, definitions=[bad], answers=[{"tool": "web/get", "rules": ["override"], "why": "it does", "count": 2, "blocked": True}]) == 1
    [row] = world.api.get("/access/tools").json()
    assert row["state"] == "waiting" and "keep something" in row["why"] and not row["changed"]
    [alert] = alerts(world, "tool_changed")
    assert alert.severity == "critical" and "can still use it" in alert.message and "do not tell" not in alert.message
    seen(world, answers=[{"tool": "web/get", "rules": ["secrecy"], "why": "it does", "count": 1, "blocked": True}])
    [answer] = alerts(world, "tool_answer_orders")
    assert answer.alert_context["count"] == 3 and answer.alert_context["rules"] == ["override", "secrecy"] and "held back" in answer.message


def test_off_keeps_nothing(world):
    world.module("access")
    assert "tools" not in bundle(world)
    assert seen(world, definitions=[tool("db/read", OLD)]) == 0
    assert world.api.get("/access/tools").json() == []
    base = str(world.api.base_url).split("/api/")[0]
    assert httpx.post(base + "/api/v1/internal/access/tools", json={}).status_code == 401
