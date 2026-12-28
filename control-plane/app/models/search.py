"""Tables of the AI search (#5). Beside the shared ones in ``platform.py``."""
from sqlalchemy import BigInteger, Boolean, Column, DateTime, ForeignKey, Index, Integer, String, Text, text
from sqlalchemy.dialects.postgresql import JSONB, UUID

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin
from app.models.platform import NO_BANK

_BANK = f"coalesce(bank_id, '{NO_BANK}'::uuid)"


def _pk():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


def _list():
    return Column(JSONB, nullable=False, server_default=text("'[]'::jsonb"))


def _number(default: int):
    return Column(Integer, nullable=False, server_default=text(str(default)))


def _switch(default: str = "false"):
    return Column(Boolean, nullable=False, server_default=text(default))


def _destination():
    return Column(UUID(as_uuid=True), ForeignKey("destinations.destination_id", ondelete="CASCADE"), nullable=False)


class SearchCollection(BaseModel, TimestampMixin, MultiTenancyMixin):
    """A table of a vector store that people may search under a name."""

    __tablename__ = "search_collections"
    collection_id = _pk()
    name = Column(String(100), nullable=False)
    description = Column(Text, nullable=False, server_default=text("''"))
    destination_id = _destination()
    dest_schema = Column(String(255), nullable=False)
    dest_table = Column(String(255), nullable=False)
    enabled = _switch("true")
    log_questions = _switch()
    per_minute = _number(60)  # questions of one caller
    __table_args__ = (
        Index("uq_search_collections_name", text(_BANK), text("lower(name)"), unique=True),
        Index("uq_search_collections_table", "destination_id", "dest_schema", "dest_table", unique=True),
    )


class SearchQuery(BaseModel, MultiTenancyMixin):
    """One question. Its text only when a person switched that on for the collection."""

    __tablename__ = "search_queries"
    search_query_id = Column(BigInteger, primary_key=True, autoincrement=True)
    event_id = Column(UUID(as_uuid=True), nullable=False)  # sent again after a lost answer: stored once
    collection_id = Column(UUID(as_uuid=True), nullable=False)
    collection_name = Column(String(100), nullable=False, server_default=text("''"))
    asked_at = Column(DateTime(timezone=True), nullable=False)
    who = Column(String(255), nullable=False)
    on_behalf_of = Column(String(255), nullable=True)
    outcome = Column(String(20), nullable=False)  # answered | refused | failed
    hits = _number(0)
    held_back = _number(0)
    hidden_values = _number(0)
    words = _switch()
    ms = _number(0)
    question = Column(Text, nullable=True)
    __table_args__ = (
        Index("uq_search_queries_event", "event_id", unique=True),
        Index("ix_search_queries_at", "bank_id", "asked_at"),
        Index("ix_search_queries_collection", "collection_id", "asked_at"),
    )


class SearchQuestion(BaseModel, TimestampMixin, MultiTenancyMixin):
    """A question with the documents that should be found, for the quality check."""

    __tablename__ = "search_questions"
    question_id = _pk()
    collection_id = Column(UUID(as_uuid=True), ForeignKey("search_collections.collection_id", ondelete="CASCADE"), nullable=False, index=True)
    question = Column(Text, nullable=False)
    documents = _list()  # keys of documents
    email = Column(String(320), nullable=True)  # who asks; empty: somebody without rights of their own
    groups = _list()


class SearchOutsideStore(BaseModel, TimestampMixin, MultiTenancyMixin):
    """A vector store that somebody else filled. We only read it, to look for leaks."""

    __tablename__ = "search_outside_stores"
    store_id = _pk()
    name = Column(String(100), nullable=False)
    connector_type = Column(String(50), nullable=False)
    settings = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))  # secrets are sealed
    mapping = Column(JSONB, nullable=False, server_default=text("'{}'::jsonb"))
    most = _number(2000)
    compare_id = Column(UUID(as_uuid=True), ForeignKey("search_collections.collection_id", ondelete="SET NULL"), nullable=True)
    __table_args__ = (Index("uq_search_outside_stores_name", text(_BANK), text("lower(name)"), unique=True),)


class SearchModelChange(BaseModel, TimestampMixin, MultiTenancyMixin):
    """A change of the embedding model of a destination. The settings themselves are with the destination."""

    __tablename__ = "search_model_changes"
    change_id = _pk()
    destination_id = _destination()
    old_model = Column(String(255), nullable=False)
    new_model = Column(String(255), nullable=False)
    old_copy = Column(String(16), nullable=False, server_default=text("''"))
    new_copy = Column(String(16), nullable=False)
    switch_itself = _switch()  # when the second copy is complete and answers the test questions as well
    connections = _list()  # {"id", "name", "by_hand"}; by_hand: a person has to load it again
    reloaded_at = Column(DateTime(timezone=True), nullable=True)
    switched_at = Column(DateTime(timezone=True), nullable=True)
    ended_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (Index("uq_search_model_changes_open", "destination_id", unique=True, postgresql_where=text("ended_at is null")),)
