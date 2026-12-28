"""People and groups of Okta and Microsoft Entra that access rules use. Migration ``o1a000000009``."""
from sqlalchemy import BigInteger, Column, DateTime, Float, ForeignKey, Integer, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, TimestampMixin


class Directory(BaseModel, TimestampMixin):
    """A source whose groups count for access rules. Without a row, its groups give nobody anything."""

    __tablename__ = "directories"
    source_id = Column(UUID(as_uuid=True), primary_key=True)
    bank_id = Column(UUID(as_uuid=True), nullable=True)
    created_by = Column(UUID(as_uuid=True), nullable=True)
    as_of = Column(DateTime(timezone=True), nullable=True)  # everything before this moment is known here
    version = Column(BigInteger, nullable=False, server_default=text("0"))  # grows when a person or group changes
    people = Column(Integer, nullable=False, server_default=text("0"))
    groups = Column(Integer, nullable=False, server_default=text("0"))
    groups_hidden = Column(Integer, nullable=False, server_default=text("0"))
    worst_seconds = Column(Float, nullable=True)
    error = Column(Text, nullable=True)
    failed_at = Column(DateTime(timezone=True), nullable=True)
    reader = Column(String(64), nullable=True)  # the run of the connect service that may write
    reader_at = Column(DateTime(timezone=True), nullable=True)  # its last sign of life


class DirectoryPerson(BaseModel):
    """Only people who may sign in, and only what the comparison needs."""

    __tablename__ = "directory_people"
    source_id = Column(UUID(as_uuid=True), ForeignKey("directories.source_id", ondelete="CASCADE"), primary_key=True)
    person_id = Column(String(255), primary_key=True)
    email = Column(String(320), nullable=False)  # lower case
    groups = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))  # lower case, through nested groups too
    mark = Column(DateTime(timezone=True), nullable=False)
