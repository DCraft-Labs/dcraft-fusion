"""Who answers for a table, and how its columns came to be over time."""
from sqlalchemy import Column, DateTime, Index, String, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin
from app.models.platform import NO_BANK


class TableOwner(BaseModel, TimestampMixin, MultiTenancyMixin):
    """One responsible person per table. ``table_ref``: schema.table at the destination, in lower case."""

    __tablename__ = "table_owners"
    owner_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    table_ref = Column(String(512), nullable=False)
    user_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    __table_args__ = (
        Index("uq_table_owners", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "table_ref", unique=True),
    )


class LineageVersion(BaseModel):
    """Where the columns of one copied table come from, from one change of the settings to the next.

    There is no foreign key: the history stays after the table is taken out of the connection.
    """

    __tablename__ = "lineage_versions"
    version_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    bank_id = Column(UUID(as_uuid=True), nullable=True)
    stream_id = Column(UUID(as_uuid=True), nullable=False)
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    digest = Column(String(64), nullable=False)
    body = Column(JSONB, nullable=False)  # services/platform/lineage_graph.py, describe()
    valid_from = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    valid_to = Column(DateTime(timezone=True), nullable=True)  # null: it is so now
    __table_args__ = (
        Index("uq_lineage_versions_now", "stream_id", unique=True, postgresql_where=text("valid_to is null")),
        Index("ix_lineage_versions_bank", "bank_id", "valid_from"),
    )
