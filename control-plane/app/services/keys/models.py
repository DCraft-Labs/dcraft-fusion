"""Tables of the customer's keys (migration ``o1a000000019``). ``key_references`` is in ``app/models/platform.py``."""
from __future__ import annotations

from sqlalchemy import BigInteger, Boolean, Column, DateTime, Index, LargeBinary, String, Text, text
from sqlalchemy.dialects.postgresql import UUID

from app.models.base import BaseModel
from app.models.platform import NO_BANK

_OF_A_BANK = text(f"coalesce(bank_id, '{NO_BANK}'::uuid)")


class CustomerDataKey(BaseModel):
    """The key of one customer that protects their stored secrets and the keys of their people. It is stored only
    wrapped: by the customer's own key service, or by ENCRYPTION_KEY when ``key_reference_id`` is empty."""

    __tablename__ = "customer_data_keys"
    data_key_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    bank_id = Column(UUID(as_uuid=True))
    key_reference_id = Column(UUID(as_uuid=True))
    wrapped = Column(Text, nullable=False)
    key_version = Column(String(1024))  # of the customer's key, as the key service names it
    active = Column(Boolean, nullable=False, server_default=text("true"))  # new values use this one
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    wrapped_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    moved_at = Column(DateTime(timezone=True))  # every stored secret of the customer follows this key since then
    __table_args__ = (Index("uq_customer_data_keys", _OF_A_BANK, unique=True, postgresql_where=text("active")),)


class PersonKey(BaseModel):
    """The key of one person, sealed with the customer's data key. When it is destroyed only the row without it stays.
    ``person_hash`` 'hash' and 'tokens' are the customer's fixed keys for hash columns and for tokens."""

    __tablename__ = "person_keys"
    key_id = Column(UUID(as_uuid=True), primary_key=True)
    bank_id = Column(UUID(as_uuid=True))
    person_hash = Column(String(64), nullable=False)
    data_key_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    sealed = Column(LargeBinary)
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    destroyed_at = Column(DateTime(timezone=True))
    erasure_request_id = Column(UUID(as_uuid=True))
    __table_args__ = (Index("uq_person_keys", _OF_A_BANK, "person_hash", unique=True, postgresql_where=text("destroyed_at IS NULL")),
                      Index("ix_person_keys_request", "erasure_request_id", postgresql_where=text("erasure_request_id IS NOT NULL")))


class KeyReader(BaseModel):
    """Who may read encrypted columns in clear: a program or person with a token of its own. Nobody at the start."""

    __tablename__ = "key_readers"
    key_reader_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    bank_id = Column(UUID(as_uuid=True), index=True)
    name = Column(String(255), nullable=False)
    token_hash = Column(String(64), nullable=False, unique=True)
    created_by = Column(UUID(as_uuid=True), nullable=False)
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    approved_by = Column(UUID(as_uuid=True))  # a second person; before that the token opens nothing
    approved_at = Column(DateTime(timezone=True))
    ended_at = Column(DateTime(timezone=True))
    used_at = Column(DateTime(timezone=True))
    unwritten = Column(BigInteger, nullable=False, server_default=text("0"))  # uses that the ledger does not hold yet
