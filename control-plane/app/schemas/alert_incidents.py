"""Request and response bodies for escalation, the time line of an alert, and the severity rule."""
from datetime import datetime
from typing import List, Literal, Optional
from uuid import UUID

from pydantic import BaseModel, ConfigDict, Field


class EscalationIn(BaseModel):
    escalation_name: str = Field(min_length=1, max_length=255)
    min_severity: Literal["info", "warning", "error", "critical"] = "critical"
    after_minutes: int = Field(ge=1, le=7 * 1440, description="How long nobody has confirmed the alert")
    repeat_minutes: Optional[int] = Field(None, ge=5, le=7 * 1440, description="Null: told once")
    channel_ids: List[UUID] = Field(min_length=1, max_length=50)
    is_active: bool = True


class EscalationOut(EscalationIn):
    model_config = ConfigDict(from_attributes=True)
    escalation_id: UUID
    active_since: datetime


class EscalationList(BaseModel):
    escalations: List[EscalationOut]


class TimelineEntry(BaseModel):
    at: datetime
    kind: Literal["raised", "joined", "sent", "not_sent", "escalated", "confirmed", "resolved", "note"]
    text: str
    detail: Optional[str] = None
    alert_id: Optional[UUID] = Field(None, description="Set when it is about another alert of the incident")
    who: Optional[UUID] = None


class Related(BaseModel):
    model_config = ConfigDict(from_attributes=True)
    alert_id: UUID
    title: str
    severity: str
    status: str
    connection_id: Optional[UUID]
    triggered_at: datetime


class Incident(BaseModel):
    """An alert with what explains it, or what it explains, and what happened when."""
    cause: Optional[Related]
    effects: List[Related]
    timeline: List[TimelineEntry]


class SeverityKind(BaseModel):
    alert_type: str
    label: str
    level: Optional[str] = Field(description="Null: depends on the case, see why")
    why: str


class SeverityRule(BaseModel):
    levels: List[dict]
    kinds: List[SeverityKind]
