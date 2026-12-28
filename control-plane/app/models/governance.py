"""Tables of access control (#5) and data residency (#9) beside the shared ones in ``platform.py``."""
from sqlalchemy import BigInteger, Boolean, CheckConstraint, Column, Date, DateTime, Index, Integer, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin
from app.models.platform import NO_BANK

_BANK = f"coalesce(bank_id, '{NO_BANK}'::uuid)"


def _pk():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


class DataPlace(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Where a system is. ``place`` is destination:<id>, source:<id> or host:<name>."""

    __tablename__ = "data_places"
    data_place_id = _pk()
    place = Column(String(300), nullable=False)
    region = Column(String(60), nullable=True)  # typed by a person
    found_region = Column(String(60), nullable=True)
    found_from = Column(String(200), nullable=True)  # in words, for the screen
    found_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (Index("uq_data_places", text(_BANK), "place", unique=True),)


class TransferNote(BaseModel, TimestampMixin, MultiTenancyMixin):
    """What a person wrote about one transfer. The facts are worked out each time."""

    __tablename__ = "transfer_notes"
    transfer_note_id = _pk()
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    place = Column(String(300), nullable=False)
    purpose = Column(Text, nullable=True)
    legal_basis = Column(String(200), nullable=True)
    safeguard = Column(String(200), nullable=True)
    recipient = Column(String(300), nullable=True)
    updated_by = Column(String(255), nullable=False)
    __table_args__ = (Index("uq_transfer_notes", "connection_id", "place", unique=True),)


class PersonalScan(BaseModel, TimestampMixin, MultiTenancyMixin):
    """The last finished scan of a table for personal data. Names and counts, never values."""

    __tablename__ = "personal_scans"
    personal_scan_id = _pk()
    table_ref = Column(String(512), nullable=False)
    destination_id = Column(UUID(as_uuid=True), nullable=True)
    scanned_at = Column(DateTime(timezone=True), nullable=False)
    columns = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    rows_read = Column(BigInteger, nullable=False, server_default=text("0"))
    complete = Column(Boolean, nullable=False, server_default=text("false"))
    __table_args__ = (Index("uq_personal_scans", text(_BANK), "table_ref", unique=True),)


class AccessLog(BaseModel, MultiTenancyMixin):
    """One decision about one call of an agent or person. No arguments, no SQL, no results."""

    __tablename__ = "access_log"
    access_log_id = Column(BigInteger, primary_key=True, autoincrement=True)
    event_id = Column(UUID(as_uuid=True), nullable=False)  # sent again after a lost answer: stored once
    at = Column(DateTime(timezone=True), nullable=False)
    subject = Column(String(255), nullable=False)
    on_behalf_of = Column(String(255), nullable=True)
    action = Column(String(20), nullable=False)  # query | tool | model | search
    engine = Column(String(255), nullable=False, server_default=text("''"))
    target = Column(String(512), nullable=False, server_default=text("''"))
    tables = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    decision = Column(String(20), nullable=False)  # allow | mask | filter | deny | lost
    reason = Column(String(1000), nullable=True)
    policy = Column(String(80), nullable=True)
    hidden = Column(Integer, nullable=False, server_default=text("0"))  # personal values taken out
    __table_args__ = (
        Index("uq_access_log_event", "event_id", unique=True),
        Index("ix_access_log_at", text(_BANK), "at"),
        Index("ix_access_log_subject", "subject", "at"),
    )


class ToolPin(BaseModel, TimestampMixin, MultiTenancyMixin):
    """What an AI tool says about itself: the text that may be used, and the last other one that was seen."""

    __tablename__ = "tool_pins"
    tool_pin_id = _pk()
    tool = Column(String(1000), nullable=False)  # <server>/<tool>, <server>/prompt:<name>, <server>/instructions:
    state = Column(String(20), nullable=False)  # approved | waiting | refused
    approved_hash = Column(String(64), nullable=True)
    approved_text = Column(Text, nullable=True)
    seen_hash = Column(String(64), nullable=True)  # differs from the approved one, or none was approved yet
    seen_text = Column(Text, nullable=True)
    seen_at = Column(DateTime(timezone=True), nullable=True)
    found = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))  # orders to the model in seen_text
    decided_by = Column(String(255), nullable=True)  # empty: approved when it was seen for the first time
    decided_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (Index("uq_tool_pins", text(_BANK), "tool", unique=True),)


class TokenReader(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Somebody who may turn tokens back into values. Another person lets them."""

    __tablename__ = "token_readers"
    token_reader_id = _pk()
    user_id = Column(UUID(as_uuid=True), nullable=False)
    alone = Column(Boolean, nullable=False, server_default=text("false"))  # false: a second person approves each time
    __table_args__ = (
        Index("uq_token_readers", text(_BANK), "user_id", unique=True),
        CheckConstraint("created_by is not null and created_by <> user_id", name="ck_token_readers_two_people"),
    )


class TokenOpening(BaseModel, TimestampMixin, MultiTenancyMixin):
    """One time that tokens are turned back. The clear values are never stored, and the tokens only until they are shown."""

    __tablename__ = "token_openings"
    token_opening_id = _pk()
    user_id = Column(UUID(as_uuid=True), nullable=False)
    reason = Column(String(1000), nullable=False)
    tokens = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    count = Column(Integer, nullable=False)
    state = Column(String(20), nullable=False)  # waiting | approved | refused | opened
    decided_by = Column(UUID(as_uuid=True), nullable=True)
    decided_at = Column(DateTime(timezone=True), nullable=True)
    valid_until = Column(DateTime(timezone=True), nullable=False)
    opened_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        Index("ix_token_openings", text(_BANK), "created_at"),
        CheckConstraint("decided_by is null or decided_by <> user_id", name="ck_token_openings_two_people"),
    )


class TransferAssessment(BaseModel, TimestampMixin, MultiTenancyMixin):
    """What people decided about one transfer, with the facts as they were when they decided. Old ones are kept."""

    __tablename__ = "transfer_assessments"
    transfer_assessment_id = _pk()
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    place = Column(String(300), nullable=False)
    state = Column(String(20), nullable=False)  # draft | asked | approved | replaced
    answers = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    facts = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))  # empty until approval is asked for
    fingerprint = Column(String(64), nullable=True)
    writers = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))  # everybody who wrote in it; none of them approves
    written_by = Column(UUID(as_uuid=True), nullable=False)
    asked_at = Column(DateTime(timezone=True), nullable=True)
    approved_by = Column(UUID(as_uuid=True), nullable=True)
    approved_at = Column(DateTime(timezone=True), nullable=True)
    remark = Column(String(2000), nullable=True)  # of the person who decided
    review_on = Column(Date, nullable=False)
    __table_args__ = (
        Index("uq_transfer_assessments_open", "connection_id", "place", unique=True, postgresql_where=text("state in ('draft', 'asked')")),
        Index("uq_transfer_assessments_approved", "connection_id", "place", unique=True, postgresql_where=text("state = 'approved'")),
        CheckConstraint("approved_by is null or approved_by <> written_by", name="ck_transfer_assessments_two_people"),
    )
