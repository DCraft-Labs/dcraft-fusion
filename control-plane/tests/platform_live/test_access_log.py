"""The log of single calls, from the policy service to the export."""
import csv
import io
import uuid
from datetime import datetime, timedelta, timezone

import httpx

from .conftest import _wait

MAIL = "ana.b@example.com"


def entries(world, **filters):
    out = world.api.get("/access/log", params=filters)
    assert out.status_code == 200, out.text
    return out.json()


def send(world, *calls):
    base = str(world.api.base_url).split("/api/")[0]
    body = [{"event_id": str(uuid.uuid4()), "at": datetime.now(timezone.utc).isoformat(), "subject": "agent:bot", "action": "tool",
             "decision": "allow", **c} for c in calls]
    out = httpx.post(base + "/api/v1/internal/access/log", json={"calls": body}, headers={"X-Worker-Token": "test-secret"})
    assert out.status_code == 200, out.text
    return body


def test_from_the_policy_service_to_the_console(world):
    from app.services.platform import policyd

    world.module("access")
    assert world.api.post("/platform/agents", json={"name": "Helper", "external_subject": "bot"}).status_code == 201
    rule = world.policy("access", {"effect": "deny"}, tools=["db/drop"], tables=[])
    policyd.post("/v1/decide", {"who": "bot", "action": "tool", "engine": "mcp:db", "tool": "db/read", "tables": [{"ref": "lake.people", "columns": []}]}, 5)
    policyd.post("/v1/decide", {"who": "bot", "action": "tool", "engine": "mcp:db", "tool": "db/drop", "tables": []}, 5)
    policyd.post("/v1/decide", {"who": MAIL, "action": "tool", "engine": "mcp:db", "tool": f"db/resource:{MAIL}", "tables": []}, 5)
    _wait(lambda: len(entries(world)) == 3, "the arrival of the log")
    stranger, denied, allowed = entries(world)
    assert (allowed["decision"], allowed["tables"], allowed["subject_name"]) == ("allow", ["lake.people"], "Helper")
    assert (denied["decision"], denied["target"], denied["policy_name"]) == ("deny", "db/drop", rule["name"]) and denied["reason"]
    assert MAIL not in str(stranger) and stranger["subject"].startswith("unknown:") and stranger["decision"] == "deny"
    assert [e["target"] for e in entries(world, decision="deny", subject="agent:bot")] == ["db/drop"]
    assert [e["target"] for e in entries(world, about="lake.people")] == ["db/read"]
    assert len(entries(world, limit=2)) == 2 and entries(world, before_id=allowed["access_log_id"]) == []


def test_sent_twice_is_stored_once(world):
    world.module("access")
    [call] = send(world, {"target": "a/b"})
    send(world, call, {"target": "a/c"})
    assert [e["target"] for e in entries(world)] == ["a/c", "a/b"]


def test_a_gap_raises_an_alert(world):
    from app.models.system import Alert

    world.module("access")
    send(world, {"subject": "service:policyd", "decision": "lost", "reason": "7 calls could not be logged"})
    world.db.rollback()
    [alert] = world.db.query(Alert).filter(Alert.alert_type == "access_log_lost")
    assert "7 calls" in alert.message and alert.severity == "critical"


def test_export(world):
    from app.models.platform import Evidence

    world.module("access")
    send(world, {"target": "=cmd()", "reason": 'a "b", c'}, {"target": "other/x", "decision": "deny"}, *[{"target": f"many/{i}"} for i in range(2500)])
    out = world.api.get("/access/log/export", params={"about": "cmd"})
    assert out.status_code == 200 and "attachment" in out.headers["content-disposition"]
    [row] = csv.DictReader(io.StringIO(out.text))
    assert row["target"] == "'=cmd()" and row["reason"] == 'a "b", c'
    assert len(list(csv.DictReader(io.StringIO(world.api.get("/access/log/export").text)))) == 2502
    world.db.rollback()
    assert world.db.query(Evidence).filter(Evidence.kind == "access_log_exported").count() >= 2


def test_old_entries_go_also_when_the_module_is_off(world):
    from app.models.governance import AccessLog
    from app.services.platform import access_schedule

    world.module("access", log_keep_days=10)
    now = datetime.now(timezone.utc)
    send(world, *[{"target": f"d/{d}", "at": (now - timedelta(days=d)).isoformat()} for d in (1, 9, 11, 400)])
    assert world.api.put("/platform/modules/access", json={"enabled": False, "options": {"log_keep_days": 10}}).status_code == 200
    access_schedule._last.clear()
    access_schedule.tick()
    world.db.rollback()
    assert sorted(t for (t,) in world.db.query(AccessLog.target)) == ["d/1", "d/9"]


def test_who_may_read(world):
    from app.auth.jwt import create_access_token
    from app.models.auth import User

    world.module("access")
    name = f"reader{uuid.uuid4().hex[:6]}"
    user = User(username=name, email=f"{name}@example.com", password_hash="x", is_active=True)
    world.db.add(user)
    world.db.commit()
    token = create_access_token(user_id=user.user_id, username=name, is_superuser=False)
    for path in ("/access/log", "/access/log/export"):
        assert world.api.get(path, headers={"Authorization": f"Bearer {token}"}).status_code == 403
    assert httpx.get(str(world.api.base_url) + "access/log").status_code in (401, 403)


def test_queries_of_the_sql_gateway(world):
    from app.services.platform import policyd

    world.module("access")
    assert world.api.post("/platform/agents", json={"name": "Helper", "external_subject": "bot"}).status_code == 201
    world.tag("lake.people", mail="personal")
    world.tag("lake.orders", total="none")
    world.policy("access", {"effect": "mask", "tags": ["personal"]}, tables=["*"])
    no = world.policy("access", {"effect": "deny"}, tables=["lake.pay"])

    def query(*tables, **claims):
        return policyd.post("/v1/data/queryflux/access", {"input": {
            "identity": {"user": "x", "attributes": claims}, "context": {"engine": "trino"},
            "action": {"operation": "table.select", "resources": [{"catalog": "iceberg", "schema": "lake", "table": t, "columns": [c]} for t, c in tables]}}}, 5)

    query(("orders", "total"), sub="bot")
    query(("orders", "total"), ("People", "mail"), sub="bot")
    query(("people", "mail"), ("pay", "x"), sub="bot")
    query(("orders", "total"))  # a token without a name
    _wait(lambda: len(entries(world)) == 4, "the arrival of the log")
    nobody, denied, masked, allowed = entries(world)
    assert (allowed["decision"], allowed["tables"], allowed["subject_name"], allowed["action"]) == ("allow", ["lake.orders"], "Helper", "query")
    assert (masked["decision"], masked["tables"]) == ("mask", ["lake.orders", "lake.people"])
    assert (denied["decision"], denied["policy_name"], denied["tables"]) == ("deny", no["name"], ["lake.people", "lake.pay"])
    assert nobody["decision"] == "deny" and nobody["reason"]
