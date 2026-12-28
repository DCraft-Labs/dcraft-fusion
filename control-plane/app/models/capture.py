"""Replication slots that capture made on PostgreSQL sources, and requested reloads."""
from sqlalchemy import BigInteger, Boolean, Column, DateTime, Integer, String, Text, UniqueConstraint, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin

WATCHED = "watched"    # in use, or kept for a paused connection
DROPPING = "dropping"  # nothing uses the source any more
DROPPED = "dropped"


class CaptureSlot(BaseModel, TimestampMixin, MultiTenancyMixin):
    """One slot name of one source. The row stays after the drop: ``dropped_at`` tells a worker
    that its saved position is no longer usable."""

    __tablename__ = "capture_slots"
    capture_slot_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    source_id = Column(UUID(as_uuid=True), nullable=False)
    slot_name = Column(String(63), nullable=False)
    status = Column(String(20), nullable=False, server_default=text("'watched'"))
    expected = Column(Boolean, nullable=False, server_default=text("false"))  # a worker has read this source
    seen_at = Column(DateTime(timezone=True), nullable=True)
    measured_at = Column(DateTime(timezone=True), nullable=True)
    held_bytes = Column(BigInteger, nullable=True)  # log the server keeps because of this slot
    wal_status = Column(String(20), nullable=True)
    is_active = Column(Boolean, nullable=True)
    drop_requested_at = Column(DateTime(timezone=True), nullable=True)
    dropped_at = Column(DateTime(timezone=True), nullable=True)
    attempts = Column(Integer, nullable=False, server_default=text("0"))
    next_try_at = Column(DateTime(timezone=True), nullable=True)
    last_error = Column(Text, nullable=True)
    drop_alert_id = Column(UUID(as_uuid=True), nullable=True)
    spill_bytes = Column(BigInteger, nullable=True)  # the server's counter at the last look, while the warning is on
    spill_alert_id = Column(UUID(as_uuid=True), nullable=True)
    log_alert_id = Column(UUID(as_uuid=True), nullable=True)
    given_up_at = Column(DateTime(timezone=True), nullable=True)  # it held more log than its source allows
    given_up_alert_id = Column(UUID(as_uuid=True), nullable=True)
    __table_args__ = (UniqueConstraint("source_id", "slot_name", name="uq_capture_slots"),)


class ConnectorState(BaseModel):
    """Where the connect service goes on reading a source. The worker decides what is in it."""

    __tablename__ = "connector_states"
    source_id = Column(UUID(as_uuid=True), primary_key=True)
    state = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    epoch = Column(BigInteger, nullable=False, server_default=text("1"))
    updated_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


class CaptureReload(BaseModel):
    """The last reload asked for on a source. The worker starts the source over once per tag."""

    __tablename__ = "capture_reloads"
    source_id = Column(UUID(as_uuid=True), primary_key=True)
    reload_tag = Column(UUID(as_uuid=True), nullable=False)
    requested_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    requested_by = Column(UUID(as_uuid=True), nullable=True)
