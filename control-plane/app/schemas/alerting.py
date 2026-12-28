"""Request and response bodies of the alert API."""
import math
import re
from datetime import datetime
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from pydantic import BaseModel, ConfigDict, EmailStr, Field, TypeAdapter, field_validator, model_validator

from app.services.alerts import channels as channel_service
from app.services.alerts import quiet, severity
from app.utils import public_http

ChannelType = Literal["email", "slack", "teams", "pagerduty", "webhook"]
Severity = Literal["info", "warning", "error", "critical"]
Metric = Literal["replication_lag_seconds", "changes_waiting", "throughput_events_per_sec",
                 "minutes_since_last_commit", "dlq_size", "failed_first_load_tables", "breaking_schema_changes",
                 "minutes_since_worker_reported", "tables_behind", "tables_lost_rows", "tables_emptier",
                 "tables_bad_values", "tables_broken_links"]
MAX_RECIPIENTS = 50
_emails = TypeAdapter(List[EmailStr])


class FromRow(BaseModel):
    model_config = ConfigDict(from_attributes=True)


# ---------------------------------------------------------------- channels


def check_channel_config(channel_type: str, config: Dict[str, Any]) -> Dict[str, Any]:
    """Only the known settings of a type, checked. Raises ValueError with a text for the user."""
    if channel_type == "email":
        recipients = config.get("recipients")
        if not isinstance(recipients, list) or not recipients:
            raise ValueError("Enter at least one email address.")
        if len(recipients) > MAX_RECIPIENTS:
            raise ValueError(f"A channel can have {MAX_RECIPIENTS} recipients at most.")
        return {"recipients": [str(r) for r in _emails.validate_python(recipients)]}
    if channel_type == "pagerduty":
        given, region = str(config.get("integration_key") or "").strip(), config.get("region") or "us"
        if not re.fullmatch(r"[0-9a-zA-Z]{32}", given):
            raise ValueError("The integration key of PagerDuty has 32 letters and digits. It is on the page of the service, under Integrations, "
                             "Events API v2.")
        if region not in channel_service.PAGERDUTY:
            raise ValueError("region must be us or eu")
        return {"integration_key": given, "region": region}
    key = "webhook_url" if channel_type in ("slack", "teams") else "url"
    address = config.get(key)
    if not isinstance(address, str) or len(address) > 2048:
        raise ValueError("Enter the webhook address.")
    public_http.parse(address)
    if channel_type in ("slack", "teams"):
        return {key: address}
    method = config.get("method", "POST")
    if method not in channel_service.WEBHOOK_METHODS:
        raise ValueError(f"method must be one of: {', '.join(channel_service.WEBHOOK_METHODS)}")
    return {key: address, "method": method}


class NotificationChannelCreate(BaseModel):
    channel_name: str = Field(min_length=1, max_length=255)
    channel_type: ChannelType
    description: Optional[str] = Field(None, max_length=2000)
    config: Dict[str, Any]
    is_active: bool = True
    rate_limit_per_hour: Optional[int] = Field(None, ge=1)
    rate_limit_per_day: Optional[int] = Field(None, ge=1)

    @model_validator(mode="after")
    def _config(self):
        self.config = check_channel_config(self.channel_type, self.config)
        return self


class NotificationChannelUpdate(BaseModel):
    channel_name: Optional[str] = Field(None, min_length=1, max_length=255)
    description: Optional[str] = Field(None, max_length=2000)
    config: Optional[Dict[str, Any]] = None
    is_active: Optional[bool] = None
    rate_limit_per_hour: Optional[int] = Field(None, ge=1)
    rate_limit_per_day: Optional[int] = Field(None, ge=1)


class NotificationChannelResponse(FromRow):
    channel_id: UUID
    channel_name: str
    channel_type: str
    description: Optional[str]
    config: Dict[str, Any]  # without the secret part of an address
    is_active: bool
    is_verified: bool
    rate_limit_per_hour: Optional[int]
    rate_limit_per_day: Optional[int]
    last_test_at: Optional[datetime]
    last_test_status: Optional[str]
    last_test_error: Optional[str]
    created_at: datetime
    updated_at: datetime

    @model_validator(mode="before")
    @classmethod
    def _hide_address(cls, row: Any) -> Any:
        if isinstance(row, dict):
            return row
        values = {name: getattr(row, name) for name in cls.model_fields}
        values["config"] = channel_service.public_config(row.channel_type, row.config)
        return values


class NotificationChannelListResponse(BaseModel):
    channels: List[NotificationChannelResponse]
    total: int
    page: int
    page_size: int
    email_ready: bool = Field(description="False: this server has no mail server, so email channels cannot send")


class NotificationChannelTestResponse(BaseModel):
    success: bool
    message: str
    delivery_time_ms: int
    tested_at: datetime


# ---------------------------------------------------------------- rules


class Condition(BaseModel):
    model_config = ConfigDict(extra="forbid")
    metric: Metric
    operator: Literal["gt", "gte", "lt", "lte", "eq", "ne"]
    value: float

    @field_validator("value")
    @classmethod
    def _finite(cls, value: float) -> float:
        if not math.isfinite(value):
            raise ValueError("value must be a number")
        return value


class RuleScope(BaseModel):
    scope_type: Literal["global", "connection", "source", "destination"] = "global"
    connection_id: Optional[UUID] = None
    source_id: Optional[UUID] = None
    destination_id: Optional[UUID] = None

    @model_validator(mode="after")
    def _one_target(self):
        for kind in ("connection", "source", "destination"):
            if (getattr(self, f"{kind}_id") is not None) != (self.scope_type == kind):
                raise ValueError(f"{kind}_id goes with the scope '{kind}' and only with it")
        return self


class AlertRuleCreate(RuleScope):
    rule_name: str = Field(min_length=1, max_length=255)
    description: Optional[str] = Field(None, max_length=2000)
    severity: Severity
    condition_type: Literal["threshold"] = "threshold"
    condition_definition: Condition
    evaluation_window_minutes: int = Field(5, ge=1, le=1440, description="How long the condition must hold")
    cooldown_minutes: int = Field(15, ge=0, le=1440, description="Rest after an alert was resolved")
    auto_resolve: bool = True
    auto_resolve_after_minutes: Optional[int] = Field(None, ge=1, le=10080, description="How long it must be clear")
    is_active: bool = True
    all_channels: bool = Field(False, description="Every active channel, also ones that are added later")
    notification_channel_ids: List[UUID] = Field(default_factory=list, max_length=50)

    @model_validator(mode="after")
    def _somebody_is_told(self):
        if not self.all_channels and not self.notification_channel_ids:
            raise ValueError("Pick at least one channel, or all of them.")
        return self


class AlertRuleUpdate(BaseModel):
    rule_name: Optional[str] = Field(None, min_length=1, max_length=255)
    description: Optional[str] = Field(None, max_length=2000)
    severity: Optional[Severity] = None
    condition_definition: Optional[Condition] = None
    evaluation_window_minutes: Optional[int] = Field(None, ge=1, le=1440)
    cooldown_minutes: Optional[int] = Field(None, ge=0, le=1440)
    auto_resolve: Optional[bool] = None
    auto_resolve_after_minutes: Optional[int] = Field(None, ge=1, le=10080)
    is_active: Optional[bool] = None
    all_channels: Optional[bool] = None
    notification_channel_ids: Optional[List[UUID]] = Field(None, max_length=50)


class AlertRuleResponse(FromRow):
    rule_id: UUID
    rule_name: str
    description: Optional[str]
    alert_type: str
    severity: str
    scope_type: str
    connection_id: Optional[UUID]
    source_id: Optional[UUID]
    destination_id: Optional[UUID]
    condition_type: str
    condition_definition: Dict[str, Any]
    condition_problem: Optional[str] = Field(None, description="Why this rule cannot be checked")
    evaluation_window_minutes: int
    cooldown_minutes: int
    auto_resolve: bool
    auto_resolve_after_minutes: Optional[int]
    is_active: bool
    last_evaluated_at: Optional[datetime]
    last_triggered_at: Optional[datetime]
    default_key: Optional[str] = Field(None, description="Set for a rule that every customer starts with")
    all_channels: bool = False
    notification_channel_ids: List[UUID] = Field(default_factory=list)
    created_at: datetime
    updated_at: datetime


class AlertRuleListResponse(BaseModel):
    rules: List[AlertRuleResponse]
    total: int
    page: int
    page_size: int


class AlertRuleTestRequest(RuleScope):
    condition_definition: Condition


class RuleTestValue(BaseModel):
    connection_id: UUID
    connection_name: str
    value: Optional[float] = Field(description="None: could not be measured")
    condition_met: Optional[bool]


class AlertRuleTestResponse(BaseModel):
    condition_met: bool
    connections: List[RuleTestValue]


class AlertEvaluationResponse(FromRow):
    evaluation_id: UUID
    rule_id: UUID
    evaluated_at: datetime
    evaluation_duration_ms: Optional[int]
    triggered: bool
    condition_met: bool
    evaluated_value: Optional[float]
    threshold_value: Optional[float]
    evaluation_error: Optional[str]


class AlertEvaluationListResponse(BaseModel):
    evaluations: List[AlertEvaluationResponse]
    total: int
    page: int
    page_size: int


# ---------------------------------------------------------------- alerts


class AlertResponse(FromRow):
    alert_id: UUID
    alert_type: str
    severity: str
    title: str
    message: str
    connection_id: Optional[UUID]
    alert_context: Optional[Dict[str, Any]]
    status: str
    triggered_at: datetime
    acknowledged_at: Optional[datetime]
    acknowledged_by: Optional[UUID]
    resolved_at: Optional[datetime]
    resolution_notes: Optional[str]
    cause_alert_id: Optional[UUID] = Field(None, description="The alert that explains this one. It is not sent by itself")
    explains: int = Field(0, description="How many open alerts have this one as their cause")

    @field_validator("severity")
    @classmethod
    def _known(cls, value: str) -> str:
        return severity.known(value)  # alerts of earlier versions may say "high"


class AlertListResponse(BaseModel):
    alerts: List[AlertResponse]
    total: int
    page: int
    page_size: int


class AlertNote(BaseModel):
    notes: Optional[str] = Field(None, max_length=2000)


class AlertAcknowledgeRequest(AlertNote):
    pass


class AlertResolveRequest(AlertNote):
    pass


class AlertHistoryResponse(FromRow):
    history_id: UUID
    previous_status: str
    new_status: str
    changed_by: Optional[UUID]
    changed_at: datetime
    notes: Optional[str]


class AlertHistoryListResponse(BaseModel):
    history: List[AlertHistoryResponse]


class AlertDelivery(BaseModel):
    log_id: UUID
    alert_id: UUID
    alert_title: Optional[str] = None
    channel_id: Optional[UUID]
    channel_name: Optional[str] = None
    channel_type: str
    status: Literal["waiting", "sent", "failed", "skipped"]
    purpose: Literal["raised", "escalated", "confirmed", "resolved"] = "raised"
    retry_count: int
    last_attempt_at: Optional[datetime] = Field(description="None: not tried yet")
    next_attempt_at: Optional[datetime]
    error_message: Optional[str]


class AlertDeliveryListResponse(BaseModel):
    deliveries: List[AlertDelivery]


# ---------------------------------------------------------------- suppressions


class AlertSuppressionCreate(BaseModel):
    suppression_name: str = Field(min_length=1, max_length=255)
    description: Optional[str] = Field(None, max_length=2000)
    scope_type: Literal["all", "rule", "connection"]
    rule_ids: Optional[List[UUID]] = Field(None, max_length=100)
    connection_ids: Optional[List[UUID]] = Field(None, max_length=100)
    start_time: datetime
    end_time: datetime
    is_recurring: bool = False
    recurrence_pattern: Optional[Dict[str, Any]] = None

    @model_validator(mode="after")
    def _complete(self):
        if self.end_time <= self.start_time:
            raise ValueError("end_time must be after start_time")
        if self.scope_type == "rule" and not self.rule_ids:
            raise ValueError("Pick at least one rule.")
        if self.scope_type == "connection" and not self.connection_ids:
            raise ValueError("Pick at least one connection.")
        if self.is_recurring:
            problem = quiet.pattern_problem(self.recurrence_pattern)
            if problem:
                raise ValueError(problem)
        return self


class AlertSuppressionUpdate(BaseModel):
    suppression_name: Optional[str] = Field(None, min_length=1, max_length=255)
    description: Optional[str] = Field(None, max_length=2000)
    end_time: Optional[datetime] = None
    is_active: Optional[bool] = None


class AlertSuppressionResponse(FromRow):
    suppression_id: UUID
    suppression_name: str
    description: Optional[str]
    scope_type: str
    rule_ids: Optional[List[UUID]]
    connection_ids: Optional[List[UUID]]
    start_time: datetime
    end_time: datetime
    is_recurring: bool
    recurrence_pattern: Optional[Dict[str, Any]]
    is_active: bool
    created_at: datetime
    updated_at: datetime


class AlertSuppressionListResponse(BaseModel):
    suppressions: List[AlertSuppressionResponse]
    total: int
    page: int
    page_size: int
