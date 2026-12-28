"""Tables used only by the upkeep module (migrations ``o1a000000001`` and ``o1a000000018``)."""
from __future__ import annotations

from sqlalchemy import Boolean, CheckConstraint, Column, DateTime, Index, Integer, String, UniqueConstraint, text
from sqlalchemy.dialects.postgresql import UUID

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin
from app.models.platform import NO_BANK, _json, _pk


class LakeTableFacts(BaseModel, TimestampMixin, MultiTenancyMixin):
    """What ``lakeops`` found out about a table, besides its size (``lake_table_stats``)."""

    __tablename__ = "lake_table_facts"
    lake_table_facts_id = _pk()
    destination_id = Column(UUID(as_uuid=True), nullable=False)
    table_ref = Column(String(512), nullable=False)
    columns = _json("[]")  # [{name, time, sortable}]
    key_columns = _json("[]")
    notes = _json("[]")  # sentences for people
    positions = _json("[]")  # [[time, sequence number]], one an hour, to tell which partitions are quiet
    waste = _json()  # bytes by what the files are good for
    waste_at = Column(DateTime(timezone=True), nullable=True)
    storage = _json()  # bytes by storage class
    storage_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        Index("uq_lake_table_facts", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "destination_id", "table_ref",
              unique=True),
    )


class LakeRetention(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Which column tells the age of a table's rows, and what a person approved.

    The number of days is ``table_rules.retention_days``. Rows are deleted only while days, column and
    destination are the approved ones.
    """

    __tablename__ = "lake_retention"
    lake_retention_id = _pk()
    table_ref = Column(String(512), nullable=False)
    time_column = Column(String(255), nullable=True)
    preview = _json()  # {rows, before, days, time_column, destination_id, job_id, ...}
    preview_at = Column(DateTime(timezone=True), nullable=True)
    approved_days = Column(Integer, nullable=True)
    approved_destination_id = Column(UUID(as_uuid=True), nullable=True)
    approved_by = Column(UUID(as_uuid=True), nullable=True)
    approved_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        Index("uq_lake_retention", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "table_ref", unique=True),
    )


class LakeWriterOptions(BaseModel, TimestampMixin, MultiTenancyMixin):
    """What a person chose for the lake writer of one connection. No row: nothing special."""

    __tablename__ = "lake_writer_options"
    connection_id = Column(UUID(as_uuid=True), primary_key=True)
    one_step = Column(Boolean, nullable=False, server_default=text("false"))  # all tables of a transaction become visible together


class LakeTableHistory(BaseModel, TimestampMixin, MultiTenancyMixin):
    """A table that is kept with every version of its rows (``upkeep_history``). The row stays when it is switched off,
    because the history itself stays in the lake."""

    __tablename__ = "lake_table_history"
    lake_table_history_id = _pk()
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    destination_id = Column(UUID(as_uuid=True), nullable=False)
    table_ref = Column(String(512), nullable=False)  # of the table itself
    mode = Column(String(10), nullable=False, server_default=text("'off'"))  # off | beside | instead (of the newest state)
    run = Column(Integer, nullable=False, server_default=text("1"))  # goes up with every change of the mode
    since = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    taken_run = Column(Integer, nullable=False, server_default=text("0"))  # the lake writer works with this run
    taken_at = Column(DateTime(timezone=True), nullable=True)
    reload_due = Column(Boolean, nullable=False, server_default=text("false"))  # load the table again once the lake writer knows
    settled_at = Column(DateTime(timezone=True), nullable=True)  # when a job last left no changes behind
    __table_args__ = (
        UniqueConstraint("connection_id", "table_ref", name="uq_lake_table_history"),
        CheckConstraint("mode IN ('off', 'beside', 'instead')", name="ck_lake_table_history_mode"),
    )


class LakeColdStorage(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Which old files of a table may move to a cheaper storage class, and what a person approved."""

    __tablename__ = "lake_cold_storage"
    lake_cold_storage_id = _pk()
    destination_id = Column(UUID(as_uuid=True), nullable=False)
    table_ref = Column(String(512), nullable=False)
    after_days = Column(Integer, nullable=True)
    storage_class = Column(String(40), nullable=True)
    preview = _json()  # {files, bytes, after_days, storage_class, job_id, ...}
    preview_at = Column(DateTime(timezone=True), nullable=True)
    approved_days = Column(Integer, nullable=True)
    approved_class = Column(String(40), nullable=True)
    approved_by = Column(UUID(as_uuid=True), nullable=True)
    approved_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        Index("uq_lake_cold_storage", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "destination_id", "table_ref", unique=True),
    )
