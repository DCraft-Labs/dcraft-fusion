"""More tables that only the cost module uses. Created by migration ``o1a000000020``."""
from sqlalchemy import BigInteger, Column, Date, DateTime, Float, ForeignKey, Index, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, TimestampMixin
from app.models.cost_watch import Owned
from app.models.platform import NO_BANK


def _count():
    return Column(BigInteger, nullable=False, server_default=text("0"))


def _words():
    return Column(Text, nullable=False, server_default=text("''"))


def _now(**kw):
    return Column(DateTime(timezone=True), nullable=False, server_default=text("now()"), **kw)


class CostToken(BaseModel, Owned):
    """Calls of language models per day. Every policyd copy writes its own totals. ``person`` is who an
    agent worked for, or empty. Each call is in one row only."""

    __tablename__ = "cost_tokens"
    cost_token_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    day = Column(Date, nullable=False)
    model = Column(String(255), nullable=False)
    caller = Column(String(255), nullable=False)
    person = Column(String(255), nullable=False, server_default=text("''"))
    instance = Column(String(64), nullable=False)
    calls = _count()
    input_tokens = _count()
    cached_tokens = _count()  # part of input_tokens
    output_tokens = _count()
    usd = Column(Float, nullable=False, server_default=text("0"))
    unpriced = _count()
    __table_args__ = (Index("uq_cost_tokens", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"),
                            "day", "model", "caller", "person", "instance", unique=True),)


class CostMove(BaseModel, Owned):
    """One query at the SQL gateway, without its literals: how often an earlier result was used again,
    and whether DuckDB gives the same as Trino."""

    __tablename__ = "cost_moves"
    cost_move_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    fingerprint = Column(String(64), nullable=False)
    sql_shape = _words()
    runs = _count()
    could_move = _count()
    moved = _count()
    fell_back = _count()  # DuckDB was asked, and Trino had to answer
    same = _count()
    different = _count()
    unclear = _count()  # compared, but a table changed meanwhile
    reused = _count()
    saved_usd = Column(Float, nullable=False, server_default=text("0"))
    could_save_usd = Column(Float, nullable=False, server_default=text("0"))
    reason = _words()  # why it stays on Trino
    difference = _words()
    result_columns = Column(JSONB(none_as_null=True), nullable=True)  # names and types, as Trino gives them
    trino_ms = Column(BigInteger, nullable=True)
    duckdb_ms = Column(BigInteger, nullable=True)
    first_same_at = Column(DateTime(timezone=True), nullable=True)
    first_seen_at = _now()
    last_seen_at = _now()
    __table_args__ = (Index("uq_cost_moves", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "fingerprint", unique=True),)


class CostSaving(BaseModel, Owned):
    """What the service in front of Trino did on one day, and whether it works."""

    __tablename__ = "cost_savings"
    cost_saving_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    day = Column(Date, nullable=False)
    runs = _count()
    reused = _count()
    moved = _count()
    saved_usd = Column(Float, nullable=False, server_default=text("0"))
    problem = _words()
    seen_at = _now()
    __table_args__ = (Index("uq_cost_savings", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "day", unique=True),)


class CostBill(BaseModel, TimestampMixin, Owned):
    """Where the bill of a cloud account is exported to, and how it is read."""

    __tablename__ = "cost_bills"
    cost_bill_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    name = Column(String(255), nullable=False)
    cloud = Column(String(20), nullable=False)
    config = Column(JSONB, nullable=False)  # the secret only as password_encrypted
    tag = Column(String(63), nullable=False)  # its value names a connection
    due_at = _now()  # next reading; moved ahead by the copy that takes the turn
    read_at = Column(DateTime(timezone=True), nullable=True)
    error = Column(Text, nullable=True)
    __table_args__ = (Index("uq_cost_bills", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "name", unique=True),)


class CostTransfer(BaseModel, Owned):
    """What moving data cost on one day, from a bill. ``kind`` is zones, regions, internet, gateway or other."""

    __tablename__ = "cost_transfers"
    cost_transfer_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    cost_bill_id = Column(UUID(as_uuid=True), ForeignKey("cost_bills.cost_bill_id", ondelete="CASCADE"), nullable=False)
    day = Column(Date, nullable=False)
    kind = Column(String(20), nullable=False)
    route = Column(String(255), nullable=False, server_default=text("''"))
    service = Column(String(255), nullable=False, server_default=text("''"))
    resource = Column(String(1024), nullable=False, server_default=text("''"))
    tag_value = Column(String(255), nullable=False, server_default=text("''"))
    gb = Column(Float, nullable=True)
    amount = Column(Float, nullable=False)
    currency = Column(String(10), nullable=False)
    __table_args__ = (Index("ix_cost_transfers", "cost_bill_id", "day"),)
