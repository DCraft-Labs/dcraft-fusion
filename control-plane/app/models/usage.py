"""How much of this product each customer uses. Counted here, and never sent anywhere."""
from sqlalchemy import BigInteger, Boolean, Column, Date, DateTime, Index, Integer, SmallInteger, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel
from app.models.platform import NO_BANK


def _count(kind=Integer):
    return Column(kind, nullable=False, server_default=text("0"))


def _id():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


class UsageState(BaseModel):
    """One row for the whole installation."""

    __tablename__ = "usage_state"
    usage_state_id = Column(SmallInteger, primary_key=True, server_default=text("1"))
    is_on = Column(Boolean, nullable=False, server_default=text("false"))
    since = Column(DateTime(timezone=True), nullable=True)
    counted_at = Column(DateTime(timezone=True), nullable=True)


class UsageRow(BaseModel):
    """Rows that one connection wrote on one day. ``upto``: the last minute that was counted."""

    __tablename__ = "usage_rows"
    connection_id = Column(UUID(as_uuid=True), primary_key=True)
    day = Column(Date, primary_key=True)
    bank_id = Column(UUID(as_uuid=True), nullable=True)
    rows_written = _count(BigInteger)
    upto = Column(DateTime(timezone=True), nullable=True)
    minutes_missing = _count()  # the writer reported nothing for them: it was stopped, or started again
    __table_args__ = (Index("ix_usage_rows", "day", "bank_id"),)


class UsageDay(BaseModel):
    """The most that a customer had on one day."""

    __tablename__ = "usage_days"
    usage_day_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True)
    day = Column(Date, nullable=False)
    connections = _count()
    connections_not_counted = _count()  # their writer does not say how many rows it wrote
    tables = _count()
    seats = _count()
    modules = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    __table_args__ = (Index("uq_usage_days", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "day", unique=True),)


class UsageReport(BaseModel):
    """The signed report of one month, for one customer or for all. Never changed afterwards."""

    __tablename__ = "usage_reports"
    usage_report_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True)
    is_everyone = Column(Boolean, nullable=False, server_default=text("false"))
    month = Column(Date, nullable=False)
    document = Column(JSONB, nullable=False)
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    __table_args__ = (Index("uq_usage_reports", "month", "is_everyone", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), unique=True),)
