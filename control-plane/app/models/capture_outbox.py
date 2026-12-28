"""Outbox tables: a table of events that an application writes, copied into one table per kind of event."""
from sqlalchemy import Column, DateTime, String, Text, text
from sqlalchemy.dialects.postgresql import UUID

from app.models.base import BaseModel


def _now():
    return Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


class CaptureOutbox(BaseModel):
    """One table of a connection that is read as events."""

    __tablename__ = "capture_outbox"
    stream_id = Column(UUID(as_uuid=True), primary_key=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    route_column = Column(String(255), nullable=False)  # its value names the destination table
    payload_column = Column(String(255), nullable=False)  # a JSON object; its fields become columns
    table_prefix = Column(String(40), nullable=False)
    updated_at = _now()
    updated_by = Column(UUID(as_uuid=True), nullable=True)


class CaptureOutboxTable(BaseModel):
    """A destination table that events were sent to. Erasure and comparison need to know these."""

    __tablename__ = "capture_outbox_tables"
    stream_id = Column(UUID(as_uuid=True), primary_key=True)
    table_name = Column(String(255), primary_key=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    route_value = Column(Text, nullable=False)
    first_seen = _now()
