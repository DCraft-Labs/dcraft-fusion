"""Comparisons of copies with their source: when they run, and what came out (migration ``o1a000000008``)."""
from __future__ import annotations

from sqlalchemy import Boolean, CheckConstraint, Column, DateTime, ForeignKey, Index, Integer, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel


def _id():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


def _now():
    return Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


def _json():
    return Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))


class ProofSchedule(BaseModel):
    __tablename__ = "proof_schedules"
    proof_schedule_id = _id()
    bank_id = Column(UUID(as_uuid=True))
    connection_id = Column(UUID(as_uuid=True), ForeignKey("connections.connection_id", ondelete="CASCADE"), nullable=False)
    table_ref = Column(String(512), nullable=False)
    options = _json()  # as services/platform/privacy_proof.queue takes them
    every_hours = Column(Integer, nullable=False)
    next_at = _now()
    enabled = Column(Boolean, nullable=False, server_default=text("true"))
    created_by = Column(UUID(as_uuid=True))
    created_at = _now()
    updated_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"), onupdate=text("now()"))
    __table_args__ = (CheckConstraint("every_hours BETWEEN 1 AND 8760", name="ck_proof_schedules_every"),
                      Index("ix_proof_schedules_next", "next_at", postgresql_where=text("enabled")))


class ProofRun(BaseModel):
    """One comparison. ``verdict`` is empty until it has finished; see ``proof_history.judge``."""

    __tablename__ = "proof_runs"
    proof_run_id = _id()
    bank_id = Column(UUID(as_uuid=True))
    proof_schedule_id = Column(UUID(as_uuid=True), ForeignKey("proof_schedules.proof_schedule_id", ondelete="SET NULL"))
    job_id = Column(UUID(as_uuid=True))
    connection_id = Column(UUID(as_uuid=True))
    destination_id = Column(UUID(as_uuid=True))
    table_ref = Column(String(512), nullable=False)
    options = _json()
    verdict = Column(String(20))
    reason = Column(Text)
    counts = _json()  # numbers only
    started_by = Column(UUID(as_uuid=True))
    started_at = _now()
    finished_at = Column(DateTime(timezone=True))
    __table_args__ = (Index("uq_proof_runs_job", "job_id", unique=True),
                      Index("ix_proof_runs_open", "started_at", postgresql_where=text("verdict IS NULL")),
                      Index("ix_proof_runs_table", "table_ref", "connection_id", text("started_at DESC")))
