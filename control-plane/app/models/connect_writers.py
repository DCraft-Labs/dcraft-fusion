"""What the writers of ``connect`` and of PostgreSQL destinations report about a table."""
from sqlalchemy import BigInteger, Column, DateTime, String, Text, text
from sqlalchemy.dialects.postgresql import UUID

from app.models.base import BaseModel


class ConnectReload(BaseModel):
    """The end of the last reload of one table. ``table_ref``: schema.table at the destination, in lower case."""

    __tablename__ = "connect_reloads"
    connection_id = Column(UUID(as_uuid=True), primary_key=True)
    table_ref = Column(String(512), primary_key=True)
    removed = Column(BigInteger, nullable=False, server_default=text("0"))
    kept_because = Column(Text, nullable=False, server_default=text("''"))  # empty: every old row was removed
    ended_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
