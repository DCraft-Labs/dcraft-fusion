"""Tables of the cost module that only it uses. Created by migration ``o1a000000003``."""
from sqlalchemy import BigInteger, Column, DateTime, Float, Integer, String, Text, UniqueConstraint, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, TimestampMixin


def _time(**kw):
    return Column(DateTime(timezone=True), **kw)


class Owned:
    bank_id = Column(UUID(as_uuid=True), nullable=True, index=True)


class CostLogin(BaseModel, TimestampMixin, Owned):
    """What we do with one warehouse login: import its history on a schedule, and watch its
    running queries. A login without a row is imported by hand and not watched."""

    __tablename__ = "cost_logins"
    destination_id = Column(UUID(as_uuid=True), primary_key=True)
    engine = Column(String(30), nullable=False)
    import_every_minutes = Column(Integer, nullable=True)  # null = by hand
    import_due_at = _time(nullable=True)
    imported_at = _time(nullable=True)  # start of the last import that worked
    import_failed_at = _time(nullable=True)
    guard_mode = Column(String(20), nullable=False, server_default=text("'off'"))
    guard_every_seconds = Column(Integer, nullable=False, server_default=text("30"))
    guard_limits = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    look_at = _time(nullable=True)  # next look; moved ahead by the copy that takes the turn
    looked_at = _time(nullable=True)
    look_error = Column(Text, nullable=True)
    look_failed_since = _time(nullable=True)


class CostStop(BaseModel, Owned):
    """A query that ran over a limit of its login, and what became of it.

    over: only watched. asked: we asked the warehouse to stop it. stopped: it is gone since.
    not_stopped: it still ran, or the warehouse refused. ended: it was over before we asked.
    """

    __tablename__ = "cost_stops"
    cost_stop_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    destination_id = Column(UUID(as_uuid=True), nullable=False)
    engine = Column(String(30), nullable=False)
    external_id = Column(String(255), nullable=False)
    subject = Column(String(255), nullable=True)
    place = Column(String(255), nullable=True)
    sql_shape = Column(Text, nullable=True)
    mode = Column(String(20), nullable=False)
    state = Column(String(20), nullable=False)
    reason = Column(Text, nullable=False)
    error = Column(Text, nullable=True)
    started_at = _time(nullable=False)
    found_at = _time(nullable=False, server_default=text("now()"))
    asked_at = _time(nullable=True)
    ended_at = _time(nullable=True)
    running_ms = Column(BigInteger, nullable=False)
    bytes_scanned = Column(BigInteger, nullable=True)
    estimated_usd = Column(Float, nullable=True)
    __table_args__ = (UniqueConstraint("destination_id", "external_id", name="uq_cost_stops"),)


class CostPlace(BaseModel, Owned):
    """A warehouse of a login, as it was set up when we last looked."""

    __tablename__ = "cost_places"
    destination_id = Column(UUID(as_uuid=True), primary_key=True)
    place = Column(String(255), primary_key=True)
    engine = Column(String(30), nullable=False)
    name = Column(String(255), nullable=False)
    size = Column(String(50), nullable=True)
    auto_stop_seconds = Column(Integer, nullable=True)  # null = never stops by itself
    seen_at = _time(nullable=False, server_default=text("now()"))


class CostPlaceHour(BaseModel, Owned):
    """Credits or DBUs of one warehouse in one hour, and the part in which no query ran."""

    __tablename__ = "cost_place_hours"
    destination_id = Column(UUID(as_uuid=True), primary_key=True)
    place = Column(String(255), primary_key=True)
    hour = _time(primary_key=True)
    engine = Column(String(30), nullable=False)
    units = Column(Float, nullable=False)
    idle_units = Column(Float, nullable=True)  # null = the warehouse does not say


class CostTeam(BaseModel, TimestampMixin, Owned):
    """People, roles, query tags or agents with a common budget. It only warns; a budget that
    stops queries is a cost rule."""

    __tablename__ = "cost_teams"
    cost_team_id = Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))
    name = Column(String(255), nullable=False)
    members = Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))
    daily_usd = Column(Float, nullable=True)
    monthly_usd = Column(Float, nullable=True)
    warn_percent = Column(Integer, nullable=False, server_default=text("80"))
    jump_factor = Column(Float, nullable=True)
