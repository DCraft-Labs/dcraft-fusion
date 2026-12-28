"""Tables used only by the privacy module (migrations ``j4d5e6f7a8b9``, ``o1a000000002`` and ``o1a000000014``)."""
from __future__ import annotations

from sqlalchemy import BigInteger, Boolean, Column, DateTime, Index, Integer, String, Text, UniqueConstraint, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel
from app.models.platform import NO_BANK


class SuppressionCheck(BaseModel):
    """When the sink of a connection last loaded the "do not load again" list.

    An active connection without a recent entry is written by something that does not
    know the list, so an erased person could come back through it.
    """

    __tablename__ = "suppression_checks"
    connection_id = Column(UUID(as_uuid=True), primary_key=True)
    reader = Column(String(255), nullable=False)
    checked_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


def _id():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


def _when(**more):
    return Column(DateTime(timezone=True), **more)


class _Times:
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    updated_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"), onupdate=text("now()"))


class _Owned(_Times):
    bank_id = Column(UUID(as_uuid=True), nullable=True)


# The tables below come with migration ``o1a000000002``, which describes them.
class EvidenceAnchor(_Owned, BaseModel):
    """The bucket that gets a copy of the ledger's latest hash."""

    __tablename__ = "evidence_anchors"
    evidence_anchor_id = _id()
    bucket = Column(String(255), nullable=False)
    prefix = Column(String(512), nullable=False, server_default=text("''"))
    region = Column(String(60))
    endpoint = Column(String(512))
    access_key = Column(String(255))
    secret_encrypted = Column(Text)
    lock_days = Column(Integer, nullable=False, server_default=text("0"))
    every_minutes = Column(Integer, nullable=False, server_default=text("60"))
    enabled = Column(Boolean, nullable=False, server_default=text("true"))
    written_seq = Column(BigInteger, nullable=False, server_default=text("0"))
    written_at = _when()
    tried_at = _when()
    error = Column(Text)
    __table_args__ = (Index("uq_evidence_anchors", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), unique=True),)


class PrivacyIntake(_Owned, BaseModel):
    """A system outside that may send erasure requests. Its token is kept as a hash only."""

    __tablename__ = "privacy_intakes"
    privacy_intake_id = _id()
    name = Column(String(255), nullable=False)
    token_hash = Column(String(64), nullable=False, unique=True)
    law = Column(String(20))
    callback_url = Column(String(1024))
    callback_secret_encrypted = Column(Text)
    created_by = Column(UUID(as_uuid=True), nullable=False)
    last_used_at = _when()
    revoked_at = _when()


class RequestFacts(_Owned, BaseModel):
    """What an erasure request has besides the erasure itself."""

    __tablename__ = "erasure_request_facts"
    erasure_request_id = Column(UUID(as_uuid=True), primary_key=True)
    law = Column(String(20))
    origin = Column(String(20), nullable=False, server_default=text("'console'"))  # console | file | intake
    privacy_intake_id = Column(UUID(as_uuid=True))
    external_ref = Column(String(255))
    excluded = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))  # tables left out because of a hold
    warned_at = _when()
    overdue_at = _when()
    told_status = Column(String(30))
    tell_after = _when()
    tell_tries = Column(Integer, nullable=False, server_default=text("0"))
    tell_error = Column(Text)
    person_for_places = Column(Text)  # encrypted; wiped when every place outside is done
    __table_args__ = (Index("uq_erasure_external", "privacy_intake_id", "external_ref", unique=True,
                            postgresql_where=text("external_ref IS NOT NULL")),)


class PrivacyPlace(_Owned, BaseModel):
    """A place with personal data that this product cannot reach, and who answers for it."""

    __tablename__ = "privacy_places"
    privacy_place_id = _id()
    name = Column(String(255), nullable=False)
    kind = Column(String(30), nullable=False)
    how = Column(Text)
    responsible_id = Column(UUID(as_uuid=True), nullable=False)
    retired_at = _when()
    way = Column(String(20), nullable=False, server_default=text("'ask'"))  # see privacy_outside.WAYS
    setup = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))  # without secrets
    login_encrypted = Column(Text)
    state = Column(String(20))  # checking | working | failed; null: nothing to check
    reason = Column(Text)
    checked_at = _when()


class PrivacyConfirmation(_Owned, BaseModel):
    """What the responsible person said about one place for one request."""

    __tablename__ = "privacy_confirmations"
    privacy_confirmation_id = _id()
    erasure_request_id = Column(UUID(as_uuid=True), nullable=False)
    privacy_place_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    name = Column(String(255), nullable=False)
    kind = Column(String(30), nullable=False)
    responsible_id = Column(UUID(as_uuid=True), nullable=False)
    outcome = Column(String(20))  # removed | expires | not_there; null = open
    note = Column(Text)
    confirmed_by = Column(UUID(as_uuid=True))
    confirmed_at = _when()
    way = Column(String(20), nullable=False, server_default=text("'ask'"))
    state = Column(String(20), nullable=False, server_default=text("'open'"))  # see privacy_outside
    facts = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    error = Column(Text)
    due_at = _when()
    next_at = _when()
    approved_by = Column(UUID(as_uuid=True))
    approved_at = _when()
    __table_args__ = (UniqueConstraint("erasure_request_id", "privacy_place_id"),)


class EraseAgainRun(_Owned, BaseModel):
    """Erase everyone again who was erased before, after a restore."""

    __tablename__ = "erase_again_runs"
    erase_again_run_id = _id()
    reason = Column(Text, nullable=False)
    connection_id = Column(UUID(as_uuid=True))
    table_ref = Column(String(512))
    status = Column(String(20), nullable=False, server_default=text("'requested'"))
    plan = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    requested_by = Column(UUID(as_uuid=True), nullable=False)
    approved_by = Column(UUID(as_uuid=True))
    closed_at = _when()


class KnownCopy(BaseModel):
    """One table in one destination that was ever filled. It stays when the connection or the destination is deleted."""

    __tablename__ = "known_copies"
    known_copy_id = _id()
    bank_id = Column(UUID(as_uuid=True))
    destination_id = Column(UUID(as_uuid=True), nullable=False)
    table_ref = Column(String(512), nullable=False)
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    facts = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))  # {schema, table, keys, steps, source_schema, source_table}
    seen_at = _when(nullable=False, server_default=text("now()"))
    gone_by = Column(UUID(as_uuid=True))  # who said that the copy does not exist any more
    gone_at = _when()
    gone_note = Column(Text)
    __table_args__ = (UniqueConstraint("destination_id", "table_ref", name="uq_known_copies"), Index("ix_known_copies_bank", "bank_id"))


class InstallationKey(_Times, BaseModel):
    """A signing key of this installation. The private half is encrypted with ENCRYPTION_KEY."""

    __tablename__ = "installation_keys"
    installation_key_id = Column(String(32), primary_key=True)
    purpose = Column(String(30), nullable=False)
    public_key = Column(Text, nullable=False)
    private_encrypted = Column(Text, nullable=False)
    retired_at = _when()
    __table_args__ = (Index("uq_installation_keys", "purpose", unique=True, postgresql_where=text("retired_at IS NULL")),)
