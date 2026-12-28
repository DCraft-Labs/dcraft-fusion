"""What the control plane knows about each copied table: how fresh it is, how many rows, how many empty values."""
from sqlalchemy import BigInteger, Boolean, Column, DateTime, Integer, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, TimestampMixin


def _id():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


def _json(default: str):
    return Column(JSONB, nullable=False, server_default=text(f"'{default}'::jsonb"))


def _time():
    return Column(DateTime(timezone=True), nullable=True)


class TableLimit(BaseModel, TimestampMixin):
    """What a person set for one table, or with an empty ``source_table`` for the whole connection. None: not set."""

    __tablename__ = "table_limits"
    table_limit_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    source_table = Column(String(512), nullable=False, server_default=text("''"))
    is_watched = Column(Boolean, nullable=True)
    time_column = Column(String(255), nullable=True)
    behind_minutes = Column(Integer, nullable=True)
    drop_percent = Column(Integer, nullable=True)
    empty_points = Column(Integer, nullable=True)
    check_values = Column(Boolean, nullable=True)  # look for bad values; off while nobody switched it on
    check_links = Column(Boolean, nullable=True)  # look for rows that point at nothing; off while nobody switched it on
    normal_values = Column(JSONB, nullable=True)  # [{column, kind}]: a person said that this is normal
    updated_by = Column(UUID(as_uuid=True), nullable=True)


class TableCheck(BaseModel, TimestampMixin):
    """The newest measurements of one table of one connection."""

    __tablename__ = "table_checks"
    table_check_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    source_table = Column(String(512), nullable=False)  # schema.table
    copy_table = Column(String(512), nullable=False)
    time_column = Column(String(255), nullable=True)  # the one that was used
    source_newest = _time()  # times without a zone are kept as if they were UTC
    copy_newest = _time()
    awaited = _time()  # the row at the source that the copy did not have yet
    behind_since = _time()  # when that row was first seen; None: the copy had everything
    fresh_at = _time()
    fresh_problem = Column(Text, nullable=True)
    row_count = Column(BigInteger, nullable=True)
    rows_before = Column(BigInteger, nullable=True)  # the most in the last 24 hours
    row_counts = _json("[]")  # [[time, rows]] of the last day
    empty_shares = _json("{}")  # what is usual, see judge.Shares
    emptier = _json("{}")  # {column: {before, now, since}}, in percent
    content_at = _time()
    content_problem = Column(Text, nullable=True)
    value_findings = _json("[]")  # see table_watch/values.py
    values_at = _time()
    values_problem = Column(Text, nullable=True)
    links_at = _time()  # when the links of this table were last looked for
    # When the table was last looked at. Set by the round itself, not by every change of the row.
    updated_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))


class TableLink(BaseModel, TimestampMixin):
    """Rows of one table that point at rows of another, and how many of them point at nothing."""

    __tablename__ = "table_links"
    table_link_id = _id()
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    sub_tenant_id = Column(UUID(as_uuid=True), nullable=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False)
    child_table = Column(String(512), nullable=False)  # schema.table at the source
    child_columns = _json("[]")
    parent_table = Column(String(512), nullable=False)
    parent_columns = _json("[]")
    origin = Column(String(20), nullable=False)  # source (a foreign key) | name (a guess) | person
    state = Column(String(20), nullable=False, server_default=text("'proposed'"))  # proposed | checked | refused
    wait_minutes = Column(Integer, nullable=True)  # how long a row may wait for the row it points at
    orphan_rows = Column(BigInteger, nullable=True)
    rows_looked_at = Column(BigInteger, nullable=True)
    waiting = _json("{}")  # {hash of a missing value: when it was first seen missing}
    examples = _json("[]")
    problem = Column(Text, nullable=True)
    checked_at = _time()
