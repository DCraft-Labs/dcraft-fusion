"""Requests and answers of the AI search routes."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from pydantic import AwareDatetime, Field

from app.schemas.platform import Out, Strict

NAME = r"^[A-Za-z0-9][A-Za-z0-9 ._-]*$"


class CollectionIn(Strict):
    name: str = Field(min_length=1, max_length=100, pattern=NAME)
    description: str = Field("", max_length=1000)
    destination_id: UUID
    dest_schema: str = Field(max_length=255)
    dest_table: str = Field(min_length=1, max_length=255)
    enabled: bool = True
    log_questions: bool = False
    per_minute: int = Field(60, ge=1, le=6000)


class CollectionPatch(Strict):
    name: Optional[str] = Field(None, min_length=1, max_length=100, pattern=NAME)
    description: Optional[str] = Field(None, max_length=1000)
    enabled: Optional[bool] = None
    log_questions: Optional[bool] = None
    per_minute: Optional[int] = Field(None, ge=1, le=6000)


class CollectionOut(Out):
    collection_id: UUID
    name: str
    description: str
    destination_id: UUID
    destination_name: str
    connector_type: str
    dest_schema: str
    dest_table: str
    enabled: bool
    log_questions: bool
    per_minute: int
    problem: Optional[str]  # why nobody can search it now
    changing: bool  # its store has a second copy at the moment
    questions_7d: int
    held_back_7d: int


class ConnectionRef(Out):
    id: UUID
    name: str
    status: str


class TableOut(Out):
    destination_id: UUID
    destination_name: str
    connector_type: str
    dest_schema: str
    dest_table: str
    connections: List[ConnectionRef]
    helper: bool
    collection_id: Optional[UUID]


class Asker(Strict):
    email: Optional[str] = Field(None, max_length=320)
    groups: List[str] = Field(default_factory=list, max_length=200)


class TryIn(Asker):
    question: str = Field(min_length=1, max_length=2000)
    limit: int = Field(10, ge=1, le=50)
    next: bool = False  # the second copy, while the model changes


class TryOut(Out):
    documents: List[str]
    held_back: int
    words_searched: bool
    note: str
    model: str


class QuestionIn(Asker):
    question: str = Field(min_length=1, max_length=2000)
    documents: List[str] = Field(min_length=1, max_length=50)


class QuestionOut(Out):
    question_id: UUID
    question: str
    documents: List[str]
    email: Optional[str]
    groups: List[str]


class QueryOut(Out):
    search_query_id: int
    collection_id: UUID
    collection_name: str
    asked_at: datetime
    who: str
    on_behalf_of: Optional[str]
    outcome: str
    hits: int
    held_back: int
    hidden_values: int
    words: bool
    ms: int
    question: Optional[str]


class RunOut(Out):
    """A job of the search service."""

    job_id: UUID
    status: str
    created_at: datetime
    finished_at: Optional[datetime]
    result: Dict[str, Any]
    error: Optional[str]


class NewModel(Strict):
    """What the second copy has for itself."""

    embed_url: str = Field(min_length=1, max_length=2000)
    embed_region: Optional[str] = Field(None, max_length=60)
    embed_auth: Literal["bearer", "api-key"] = "bearer"
    embed_api_key: Optional[str] = Field(None, max_length=5000)
    embed_model: str = Field(min_length=1, max_length=255)
    embed_dimensions: int = Field(ge=1, le=16000)
    embed_send_dimensions: bool = False
    metric: Literal["cosine", "dot", "l2"] = "cosine"
    piece_size: int = Field(1500, ge=100, le=20000)
    piece_overlap: int = Field(200, ge=0, le=10000)
    word_forms: Literal["", "german", "english", "german and english"] = ""
    index: Optional[str] = Field(None, max_length=255)  # only Pinecone
    switch_itself: bool = False  # when the second copy is complete and answers the test questions as well


class SwitchIn(Strict):
    anyway: bool = False  # although the second copy is not complete


class ReloadOut(Out):
    id: UUID
    name: str
    by_hand: bool


class ChangeOut(Out):
    change_id: UUID
    old_model: str
    new_model: str
    created_at: datetime
    reloaded_at: Optional[datetime]
    switched_at: Optional[datetime]
    ended_at: Optional[datetime]
    switch_itself: bool
    connections: List[ReloadOut]


class TableCount(Out):
    dest_schema: str
    dest_table: str
    last: Optional[RunOut]


class MeasuredOut(Out):
    """The last time the test questions of a collection were asked."""

    collection_id: UUID
    name: str
    last: Optional[RunOut]


class ModelOut(Out):
    destination_id: UUID
    destination_name: str
    connector_type: str
    current: Dict[str, Any]  # the settings of the copy that is searched, without the key
    change: Optional[ChangeOut]
    against: List[str]  # what speaks against switching now
    reload: Optional[RunOut]
    would_reload: List[ReloadOut]
    tables: List[TableCount]
    measured: List[MeasuredOut]  # collections with test questions
    past: List[ChangeOut]


class MappingIn(Strict):
    schema_: str = Field("", max_length=255, alias="schema")
    collection: str = Field("", max_length=255)
    id_field: str = Field("", max_length=255)
    text_fields: List[str] = Field(min_length=1, max_length=20)
    rights_fields: List[str] = Field(default_factory=list, max_length=20)
    document_field: str = Field("", max_length=255)


class StoreIn(Strict):
    name: str = Field(min_length=1, max_length=100, pattern=NAME)
    connector_type: str
    settings: Dict[str, Any] = {}
    mapping: MappingIn
    most: int = Field(2000, ge=1, le=20000)
    compare_id: Optional[UUID] = None


class StorePatch(Strict):
    name: Optional[str] = Field(None, min_length=1, max_length=100, pattern=NAME)
    settings: Optional[Dict[str, Any]] = None
    mapping: Optional[MappingIn] = None
    most: Optional[int] = Field(None, ge=1, le=20000)
    compare_id: Optional[UUID] = None


class StoreOut(Out):
    store_id: UUID
    name: str
    connector_type: str
    settings: Dict[str, Any]
    mapping: Dict[str, Any]
    most: int
    compare_id: Optional[UUID]
    last: Optional[RunOut]


# ---------------------------------------------------------------- from the search service

class QueryIn(Strict):
    event_id: UUID
    collection_id: UUID
    asked_at: AwareDatetime
    who: str
    on_behalf_of: str = ""
    outcome: Literal["answered", "refused", "failed"]
    hits: int = Field(0, ge=0)
    held_back: int = Field(0, ge=0)
    hidden_values: int = Field(0, ge=0)
    words: bool = False
    ms: int = Field(0, ge=0)
    question: Optional[str] = None


class QueriesIn(Strict):
    bank_id: Optional[UUID] = None
    queries: List[QueryIn] = Field(max_length=1000)
