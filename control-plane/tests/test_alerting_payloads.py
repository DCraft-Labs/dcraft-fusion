"""
The alerting create forms must send exactly what the API accepts.

The JSON is produced by the UI's own builders (frontend/.../alerts/components/payloads.ts,
transpiled with the frontend's TypeScript) and validated against the create schemas.
Also covers the checks in app/api/alerting_rules.py and alerting_suppressions.py.
"""
import json
import shutil
import subprocess
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace
from uuid import uuid4

import pytest
from fastapi import HTTPException
from pydantic import ValidationError

from app.api import alerting_rules, alerting_suppressions as api
from app.services.alerts import measure, severity
from app.schemas.alert_incidents import EscalationIn
from app.schemas.alerting import (
    AlertAcknowledgeRequest,
    AlertRuleCreate,
    AlertSuppressionCreate,
    AlertSuppressionUpdate,
    NotificationChannelCreate,
)

FRONTEND = Path(__file__).resolve().parents[2] / "frontend"
PAYLOADS_TS = FRONTEND / "src/pages/alerts/components/payloads.ts"
TYPESCRIPT = FRONTEND / "node_modules/typescript"
ID = "11111111-1111-4111-8111-111111111111"

RUNNER = """
const fs = require("fs");
const ts = require(process.argv[1]);
const js = ts.transpileModule(fs.readFileSync(process.argv[2], "utf8"),
  { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText;
const m = { exports: {} };
new Function("module", "exports", js)(m, m.exports);
const calls = JSON.parse(fs.readFileSync(0, "utf8"));
process.stdout.write(JSON.stringify(calls.map(([fn, ...args]) => m.exports[fn](...args))));
"""


def ui(*calls):
    """Run UI functions; each call is (name, *args)."""
    if not shutil.which("node") or not TYPESCRIPT.exists():
        pytest.skip("needs node and frontend/node_modules")
    out = subprocess.run(
        ["node", "-e", RUNNER, str(TYPESCRIPT), str(PAYLOADS_TS)],
        input=json.dumps(calls), capture_output=True, text=True, check=True,
    )
    return json.loads(out.stdout)


def channel_form(**over):
    return {
        "name": " Ops ", "type": "slack", "webhook_url": "https://hooks.example.com/x",
        "webhook_method": "POST", "integration_key": "", "region": "eu", "email_recipients": "a@x.com, b@x.com", "rate_limit_per_hour": "", "rate_limit_per_day": "", **over,
    }


def rule_form(**over):
    return {
        "name": "Lag", "severity": "warning", "scope_type": "global",
        "scope_id": "", "metric": "replication_lag_seconds", "operator": "gt", "threshold": "30",
        "window_minutes": "5", "all_channels": False, "channels": [ID], "auto_resolve": True, "auto_resolve_minutes": "", **over,
    }


def suppression_form(**over):
    return {
        "name": "Maintenance", "scope_type": "all", "scope_id": "", "start_at": "2030-01-01T10:00",
        "end_at": "2030-01-01T11:00", "recurring": False, "days": [], "daily_start": "",
        "daily_end": "", "reason": "", **over,
    }


@pytest.mark.parametrize("channel_type", ["slack", "teams", "email", "webhook"])
def test_channel_payload_is_accepted(channel_type):
    form = channel_form(type=channel_type, rate_limit_per_hour="10")
    errors, body = ui(("validateChannel", form), ("buildChannelPayload", form))
    assert errors == {}
    model = NotificationChannelCreate.model_validate(body)
    assert model.channel_name == "Ops"
    assert set(body) <= set(NotificationChannelCreate.model_fields)


@pytest.mark.parametrize("scope", ["global", "connection", "source", "destination"])
@pytest.mark.parametrize("operator", ["gt", "gte", "lt", "lte", "eq", "ne"])
def test_rule_payload_is_accepted(scope, operator):
    form = rule_form(scope_type=scope, scope_id="" if scope == "global" else ID, operator=operator)
    errors, body = ui(("validateRule", form), ("buildRulePayload", form))
    assert errors == {}
    model = AlertRuleCreate.model_validate(body)
    assert set(body) <= set(AlertRuleCreate.model_fields)
    for kind in ("connection", "source", "destination"):
        assert (getattr(model, f"{kind}_id") is not None) == (scope == kind)
    assert model.auto_resolve is True


def test_rule_payload_empty_and_set_durations():
    empty, filled = ui(
        ("buildRulePayload", rule_form(window_minutes="")),
        ("buildRulePayload", rule_form(auto_resolve_minutes="20")),
    )
    assert "evaluation_window_minutes" not in empty  # never NaN / null
    assert AlertRuleCreate.model_validate(empty).evaluation_window_minutes == 5
    model = AlertRuleCreate.model_validate(filled)
    assert (model.auto_resolve, model.auto_resolve_after_minutes) == (True, 20)


def test_the_ui_offers_exactly_the_metrics_that_can_be_measured():
    options = (PAYLOADS_TS.parent / "alert-options.ts").read_text()
    block = options.split("METRICS = [")[1].split("];")[0]
    values = [line.split('value: "')[1].split('"')[0] for line in block.splitlines() if 'value: "' in line]
    assert set(values) == set(measure.METRICS)
    for body in ui(*[("buildRulePayload", rule_form(metric=v)) for v in values]):
        AlertRuleCreate.model_validate(body)


def test_pagerduty_needs_a_whole_key():
    good, bad = channel_form(type="pagerduty", integration_key=" " + "a1" * 16), channel_form(type="pagerduty", integration_key="a1")
    errors, body, problem = ui(("validateChannel", good), ("buildChannelPayload", good), ("validateChannel", bad))
    assert errors == {} and list(problem) == ["integration_key"]
    assert NotificationChannelCreate.model_validate(body).config["region"] == "eu"


def test_a_rule_can_tell_every_channel():
    form = rule_form(all_channels=True, channels=[])
    errors, body = ui(("validateRule", form), ("buildRulePayload", form))
    assert errors == {} and AlertRuleCreate.model_validate(body).all_channels is True


def test_escalation_payload_is_accepted():
    form = {"name": "On call", "min_severity": "error", "after_minutes": "15", "repeat_minutes": "", "channels": [ID], "is_active": True}
    errors, once, again, bad = ui(("validateEscalation", form), ("buildEscalationPayload", form),
                                  ("buildEscalationPayload", {**form, "repeat_minutes": "30"}),
                                  ("validateEscalation", {**form, "after_minutes": "0", "repeat_minutes": "2", "channels": []}))
    assert errors == {} and set(bad) == {"after_minutes", "repeat_minutes", "channels"}
    assert EscalationIn.model_validate(once).repeat_minutes is None and EscalationIn.model_validate(again).repeat_minutes == 30


def test_the_ui_names_every_alert_as_the_server_does():
    block = (PAYLOADS_TS.parent / "alert-options.ts").read_text().split("ENGINE_ALERTS: Record<string, string> = {")[1].split("};")[0]
    names = dict(line.strip().rstrip(",").split(": ", 1) for line in block.splitlines() if ": " in line)
    assert {k: json.loads(v) for k, v in names.items()} == {k: v.label for k, v in severity.KINDS.items()}


def test_rule_without_a_channel_is_blocked_in_the_ui_too():
    form = rule_form(channels=[])
    errors, body = ui(("validateRule", form), ("buildRulePayload", form))
    assert "channels" in errors
    with pytest.raises(ValidationError):
        AlertRuleCreate.model_validate(body)


@pytest.mark.parametrize(
    "over",
    [
        {},
        {"scope_type": "connection", "scope_id": ID, "reason": "upgrade"},
        {"scope_type": "rule", "scope_id": ID},
        {"recurring": True, "days": ["Sat"], "daily_start": "22:00", "daily_end": "02:00"},
    ],
)
def test_suppression_payload_is_accepted(over):
    form = suppression_form(**over)
    errors, body = ui(("validateSuppression", form), ("buildSuppressionPayload", form))
    assert errors == {}
    model = AlertSuppressionCreate.model_validate(body)
    assert set(body) <= set(AlertSuppressionCreate.model_fields)
    assert model.end_time > model.start_time


def test_suppress_from_alert_payload_is_accepted():
    (body,) = ui(("buildAlertSuppressionPayload", "x" * 400, ID, 4))
    model = AlertSuppressionCreate.model_validate(body)
    assert len(model.suppression_name) == 255
    assert model.end_time - model.start_time == timedelta(hours=4)


@pytest.mark.parametrize("end", ["2030-01-01T10:00", "2030-01-01T09:00", ""])
def test_suppression_needs_an_end_after_start(end):
    (errors,) = ui(("validateSuppression", suppression_form(end_at=end)))
    assert "end_at" in errors


def test_empty_object_is_a_valid_acknowledge_body():
    assert AlertAcknowledgeRequest.model_validate({}).notes is None


# ---------------------------------------------------------------- route fixes


class FakeQuery:
    def __init__(self, result):
        self.result = result

    def filter(self, *_):
        return self

    order_by = offset = limit = join = filter

    def first(self):
        return self.result

    def all(self):
        return self.result

    def count(self):
        return len(self.result)


class FakeSession:
    """Returns the queued results, one per query()."""

    def __init__(self, *results):
        self.results = list(results)
        self.added = []

    def query(self, *_):
        return FakeQuery(self.results.pop(0))

    def add(self, row):
        self.added.append(row)

    def commit(self):
        pass

    def refresh(self, _):
        pass


USER = SimpleNamespace(user_id=uuid4(), bank_id=uuid4(), sub_tenant_id=uuid4())


def test_suppression_checks_every_connection():
    now = datetime.now(timezone.utc)
    data = AlertSuppressionCreate(
        suppression_name="s", scope_type="connection", connection_ids=[uuid4(), uuid4()],
        start_time=now, end_time=now + timedelta(hours=1),
    )
    db = FakeSession(None, object())  # first id is not this tenant's
    with pytest.raises(HTTPException) as exc:
        api.create_alert_suppression(data, db=db, current_user=USER)
    assert exc.value.status_code == 404
    assert db.added == []


def test_suppression_update_rejects_end_before_start():
    start = datetime(2030, 1, 1, tzinfo=timezone.utc)
    db = FakeSession(SimpleNamespace(start_time=start))
    with pytest.raises(HTTPException) as exc:
        api.update_alert_suppression(
            uuid4(), AlertSuppressionUpdate(end_time=datetime(2029, 1, 1)), db=db, current_user=USER,
        )
    assert exc.value.status_code == 400


def test_evaluations_are_returned_for_a_rule():
    now = datetime.now(timezone.utc)
    row = SimpleNamespace(
        evaluation_id=uuid4(), rule_id=uuid4(), evaluated_at=now, triggered=True,
        condition_met=True, evaluated_value=42, threshold_value=30, evaluation_error=None,
        evaluation_duration_ms=3,
    )
    db = FakeSession(object(), [row])  # the rule, then its evaluations
    result = alerting_rules.list_rule_evaluations(
        row.rule_id, page=1, page_size=50, db=db, current_user=USER)
    assert result.evaluations[0].triggered is True
    assert result.evaluations[0].evaluated_value == 42
