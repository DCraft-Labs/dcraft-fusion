"""Alert rules, notification channels, deliveries and suppressions.

The columns are the ones the migrations create (2512af1df83a and the ones after it).
"""
from sqlalchemy import ARRAY, Boolean, Column, DateTime, ForeignKey, Integer, Numeric, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, TimestampMixin


def _id():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


def _flag(default: str):
    return Column(Boolean, nullable=False, server_default=text(default))


def _json(default: str):
    return Column(JSONB, nullable=False, server_default=text(f"'{default}'::jsonb"))


class NotificationChannel(BaseModel, TimestampMixin):
    """Where alerts are sent. The types are in services/alerts/channels.py."""

    __tablename__ = "notification_channels"

    channel_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    channel_name = Column(String(255), nullable=False)
    channel_type = Column(String(50), nullable=False, index=True)
    description = Column(Text, nullable=True)
    config = Column(JSONB, nullable=False)  # addresses are encrypted, see services/alerts/channels.py
    is_active = _flag("true")
    is_verified = _flag("false")
    verified_at = Column(DateTime(timezone=True), nullable=True)
    last_test_at = Column(DateTime(timezone=True), nullable=True)
    last_test_status = Column(String(50), nullable=True)
    last_test_error = Column(Text, nullable=True)
    rate_limit_per_hour = Column(Integer, nullable=True)
    rate_limit_per_day = Column(Integer, nullable=True)
    created_by = Column(UUID(as_uuid=True), nullable=True)
    updated_by = Column(UUID(as_uuid=True), nullable=True)
    is_deleted = _flag("false")


class AlertRule(BaseModel, TimestampMixin):
    """Raises an alert for a connection when a measurement stays past a limit."""

    __tablename__ = "alert_rules"

    rule_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    rule_name = Column(String(255), nullable=False)
    description = Column(Text, nullable=True)
    alert_type = Column(String(50), nullable=False, index=True)
    severity = Column(String(50), nullable=False, index=True)
    scope_type = Column(String(50), nullable=False)
    scope_id = Column(UUID(as_uuid=True), nullable=True)
    connection_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    source_id = Column(UUID(as_uuid=True), nullable=True)
    destination_id = Column(UUID(as_uuid=True), nullable=True)
    condition_type = Column(String(50), nullable=False)
    condition_definition = Column(JSONB, nullable=False)
    threshold_value = Column(Numeric, nullable=True)
    evaluation_interval_minutes = Column(Integer, nullable=False, server_default=text("5"))
    evaluation_window_minutes = Column(Integer, nullable=False, server_default=text("15"))
    cooldown_minutes = Column(Integer, nullable=False, server_default=text("15"))
    auto_resolve = _flag("true")
    auto_resolve_after_minutes = Column(Integer, nullable=True)
    is_active = _flag("true")
    last_evaluated_at = Column(DateTime(timezone=True), nullable=True)
    last_triggered_at = Column(DateTime(timezone=True), nullable=True)
    created_by = Column(UUID(as_uuid=True), nullable=True)
    updated_by = Column(UUID(as_uuid=True), nullable=True)
    is_deleted = _flag("false")
    default_key = Column(String(50), nullable=True)  # which of the rules every customer starts with, see defaults.py
    all_channels = _flag("false")  # sent to every active channel, also ones that are added later


class AlertRuleChannel(BaseModel, TimestampMixin):
    """The channels a rule notifies."""

    __tablename__ = "alert_rule_channels"

    rule_id = Column(UUID(as_uuid=True), ForeignKey("alert_rules.rule_id", ondelete="CASCADE"), primary_key=True)
    channel_id = Column(UUID(as_uuid=True), ForeignKey("notification_channels.channel_id", ondelete="CASCADE"),
                        primary_key=True)


class AlertEvaluation(BaseModel, TimestampMixin):
    """One check of one rule over all connections in its scope."""

    __tablename__ = "alert_evaluations"

    evaluation_id = _id()
    rule_id = Column(UUID(as_uuid=True), ForeignKey("alert_rules.rule_id"), nullable=False, index=True)
    evaluated_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"), index=True)
    evaluation_duration_ms = Column(Integer, nullable=True)
    triggered = Column(Boolean, nullable=False)  # an alert was raised by this check
    condition_met = Column(Boolean, nullable=False)  # at least one connection is past the limit
    evaluated_value = Column(Numeric, nullable=True)  # the worst measurement
    threshold_value = Column(Numeric, nullable=True)
    evaluation_data = _json("{}")  # {"connections": {id: {value, met, since}}}
    evaluation_error = Column(Text, nullable=True)


class AlertHistory(BaseModel, TimestampMixin):
    """Who changed the state of an alert, and when."""

    __tablename__ = "alert_history"

    history_id = _id()
    alert_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    changed_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"), index=True)
    changed_by = Column(UUID(as_uuid=True), nullable=True)
    previous_status = Column(String(50), nullable=False)
    new_status = Column(String(50), nullable=False)
    notes = Column(Text, nullable=True)


class AlertNotificationLog(BaseModel, TimestampMixin):
    """The delivery of one alert to one channel: waiting, sent, failed or skipped."""

    __tablename__ = "alert_notification_logs"

    log_id = _id()
    alert_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    channel_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    rule_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sent_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"), index=True)
    channel_type = Column(String(50), nullable=False)
    status = Column(String(50), nullable=False)
    retry_count = Column(Integer, nullable=False, server_default=text("0"))
    response_code = Column(String(50), nullable=True)
    error_message = Column(Text, nullable=True)
    delivery_time_ms = Column(Integer, nullable=True)
    notification_content = Column(JSONB, nullable=False)
    notification_metadata = _json("{}")  # {"next_attempt_at": ...} while waiting
    purpose = Column(String(20), nullable=False, server_default=text("'raised'"))  # raised, escalated, confirmed or resolved
    escalation_id = Column(UUID(as_uuid=True), nullable=True)
    round = Column(Integer, nullable=False, server_default=text("0"))  # how often this escalation told this channel before


class AlertEscalation(BaseModel, TimestampMixin):
    """Who is told when nobody has confirmed an alert after some time."""

    __tablename__ = "alert_escalations"

    escalation_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True)
    escalation_name = Column(String(255), nullable=False)
    min_severity = Column(String(20), nullable=False)
    after_minutes = Column(Integer, nullable=False)
    repeat_minutes = Column(Integer, nullable=True)  # None: told once
    channel_ids = _json("[]")
    is_active = _flag("true")
    active_since = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))  # older alerts are left alone
    created_by = Column(UUID(as_uuid=True), nullable=True)
    updated_by = Column(UUID(as_uuid=True), nullable=True)


class AlertSuppression(BaseModel, TimestampMixin):
    """A period in which alerts are recorded but not sent."""

    __tablename__ = "alert_suppressions"

    suppression_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    suppression_name = Column(String(255), nullable=False)
    description = Column(Text, nullable=True)
    scope_type = Column(String(50), nullable=False)
    rule_ids = Column(ARRAY(UUID(as_uuid=True)), nullable=True)
    connection_ids = Column(ARRAY(UUID(as_uuid=True)), nullable=True)
    start_time = Column(DateTime(timezone=True), nullable=False, index=True)
    end_time = Column(DateTime(timezone=True), nullable=False, index=True)
    is_recurring = _flag("false")
    recurrence_pattern = Column(JSONB, nullable=True)
    is_active = _flag("true")
    created_by = Column(UUID(as_uuid=True), nullable=True)
    updated_by = Column(UUID(as_uuid=True), nullable=True)
