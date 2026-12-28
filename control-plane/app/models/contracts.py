"""What was agreed about a table, what the writers found, and who let a change of its steps go live."""
from sqlalchemy import (
    BigInteger, Boolean, CheckConstraint, Column, Date, DateTime, ForeignKey, Index, Integer, String, Text, text,
)
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin


def _id():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


class DataContract(BaseModel, TimestampMixin, MultiTenancyMixin):
    """The contract of one copied table, as it is now."""

    __tablename__ = "data_contracts"
    contract_id = _id()
    stream_id = Column(UUID(as_uuid=True), ForeignKey("streams.stream_id", ondelete="CASCADE"), nullable=False, unique=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    number = Column(Integer, nullable=False, server_default=text("1"))
    enabled = Column(Boolean, nullable=False, server_default=text("true"))
    body = Column(JSONB, nullable=False)  # services/platform/contracts_body.py


class DataContractVersion(BaseModel):
    __tablename__ = "data_contract_versions"
    contract_id = Column(UUID(as_uuid=True), ForeignKey("data_contracts.contract_id", ondelete="CASCADE"), primary_key=True)
    number = Column(Integer, primary_key=True, autoincrement=False)
    enabled = Column(Boolean, nullable=False)
    body = Column(JSONB, nullable=False)
    reason = Column(Text, nullable=False, server_default=text("''"))
    created_by = Column(UUID(as_uuid=True), nullable=True)
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


class DataContractCount(BaseModel):
    """Rows that broke a rule, per day. ``rule_id`` '' counts the rows that were checked."""

    __tablename__ = "data_contract_counts"
    contract_id = Column(UUID(as_uuid=True), ForeignKey("data_contracts.contract_id", ondelete="CASCADE"), primary_key=True)
    number = Column(Integer, primary_key=True, autoincrement=False)
    rule_id = Column(String(300), primary_key=True)
    day = Column(Date, primary_key=True)
    rows = Column(BigInteger, nullable=False, server_default=text("0"))
    last_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


class ContractReader(BaseModel):
    """What the writer of a connection last said: the rules it has, and what it waits for."""

    __tablename__ = "data_contract_readers"
    connection_id = Column(UUID(as_uuid=True), primary_key=True)
    digest = Column(String(64), nullable=False)
    waiting = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))  # [{contract_id, rule_id, rows, since}]
    seen_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


class TransformCheck(BaseModel, MultiTenancyMixin):
    """A change of transform steps that was tried on sample rows. Holds counts and names, never values."""

    __tablename__ = "transform_checks"
    check_id = _id()
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    source_schema = Column(String(255), nullable=False)
    source_table = Column(String(255), nullable=False)
    digest = Column(String(64), nullable=False)  # of the steps and keys before and after
    status = Column(String(20), nullable=False)
    findings = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    sample_rows = Column(Integer, nullable=False, server_default=text("0"))
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    confirmed_by = Column(UUID(as_uuid=True), nullable=True)
    confirmed_at = Column(DateTime(timezone=True), nullable=True)
    used_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        CheckConstraint("status in ('passed','needs_person','confirmed','refused')", name="ck_transform_checks_status"),
        Index("ix_transform_checks_digest", "connection_id", "digest", "created_at"),
    )
