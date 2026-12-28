"""What people choose about capture: columns, reloads of single tables, how a connection copies."""
from sqlalchemy import BigInteger, Column, DateTime, Index, Integer, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel


def _when(**kw):
    return Column(DateTime(timezone=True), **kw)


def _now():
    return _when(nullable=False, server_default=text("now()"))


class CaptureColumns(BaseModel):
    """The choice of columns that the workers apply. No row: every column under its own name."""

    __tablename__ = "capture_columns"
    stream_id = Column(UUID(as_uuid=True), primary_key=True)
    columns = Column(JSONB(none_as_null=True), nullable=True)  # names at the source; empty: all
    renames = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    emptied = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))  # copied earlier, now sent as null
    updated_at = _now()
    updated_by = Column(UUID(as_uuid=True), nullable=True)


class CaptureTableReload(BaseModel):
    """The last reload asked for on one table of one connection. The worker does it once per tag."""

    __tablename__ = "capture_table_reloads"
    stream_id = Column(UUID(as_uuid=True), primary_key=True)
    reload_tag = Column(UUID(as_uuid=True), nullable=False)
    key_from = Column(JSONB(none_as_null=True), nullable=True)
    key_to = Column(JSONB(none_as_null=True), nullable=True)
    requested_at = _now()
    requested_by = Column(UUID(as_uuid=True), nullable=True)


class CaptureMode(BaseModel):
    """How a connection copies. No row: load once, then follow the changes, and go on after any change of columns."""

    __tablename__ = "capture_modes"
    connection_id = Column(UUID(as_uuid=True), primary_key=True)
    copy_mode = Column(String(20), nullable=False, server_default=text("'follow'"))
    repeat_minutes = Column(Integer, nullable=True)
    next_copy_at = _when(nullable=True)
    last_copy_at = _when(nullable=True)
    on_breaking_change = Column(String(20), nullable=False, server_default=text("'continue'"))
    updated_at = _now()
    updated_by = Column(UUID(as_uuid=True), nullable=True)


class CaptureHold(BaseModel):
    """A breaking change of a table for which a connection waits until a person decides."""

    __tablename__ = "capture_holds"
    __table_args__ = (Index("uq_capture_holds", "stream_id", "fingerprint", unique=True),)
    hold_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    stream_id = Column(UUID(as_uuid=True), nullable=False)
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    fingerprint = Column(String(64), nullable=False)
    changes = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    status = Column(String(20), nullable=False, server_default=text("'waiting'"))  # continued, reloaded, gone
    opened_at = _now()
    decided_at = _when(nullable=True)
    decided_by = Column(UUID(as_uuid=True), nullable=True)


class CaptureTableColumns(BaseModel):
    """What the source itself says about the identity of its columns: a new name is not a new column."""

    __tablename__ = "capture_table_columns"
    source_id = Column(UUID(as_uuid=True), primary_key=True)
    schema_name = Column(String(255), primary_key=True)
    table_name = Column(String(255), primary_key=True)
    column_ids = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))  # name -> number at the source
    renames = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))  # [{from, to, at}], oldest first
    look_wanted_at = _when(nullable=True)  # the schema watch looks at the source soon


class CaptureSourceSettings(BaseModel):
    """How gently a source is read, and when its replication slot is given up."""

    __tablename__ = "capture_source_settings"
    source_id = Column(UUID(as_uuid=True), primary_key=True)
    page_pause_ms = Column(Integer, nullable=False, server_default=text("0"))
    slow_page_ms = Column(Integer, nullable=True)
    slot_limit_bytes = Column(BigInteger, nullable=True)
    spill_alert_bytes = Column(BigInteger, nullable=True)  # PostgreSQL: warn over this much written to disk between two looks
    updated_at = _now()
    updated_by = Column(UUID(as_uuid=True), nullable=True)


class CaptureLog(BaseModel):
    """How long a source keeps its log, and up to what time we have read it."""

    __tablename__ = "capture_logs"
    source_id = Column(UUID(as_uuid=True), primary_key=True)
    read_until = _when(nullable=False)
    measured_at = _when(nullable=True)
    kept_seconds = Column(BigInteger, nullable=True)  # empty: without an end, or not known; the note says which
    note = Column(Text, nullable=True)
    alert_id = Column(UUID(as_uuid=True), nullable=True)
