"""Slow work of the search service. Payloads hold only IDs: the service fetches settings when it starts."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.platform import PlatformJob
from app.models.search import SearchCollection, SearchOutsideStore, SearchQuestion
from app.models.source_destination import Destination
from app.services.platform import connect_settings, jobs, search_collections

QUALITY, COUNT, LEAKS, RELOAD, REMOVE = "search_quality", "search_count", "search_leaks", "search_reload", "search_remove"
RELEASE = "search_release"


class Gone(LookupError):
    """What the job is about is not there any more."""


def _add(db: Session, kind: str, bank_id: Optional[UUID], key: str, payload: Dict[str, Any], **more: Any) -> Optional[PlatformJob]:
    return jobs.enqueue(db, module="search", kind=kind, bank_id=bank_id, payload=payload, dedupe_key=f"{kind}:{key}",
                        **{"max_attempts": 2, **more})


def quality(db: Session, collection: SearchCollection) -> Optional[PlatformJob]:
    return _add(db, QUALITY, collection.bank_id, str(collection.collection_id), {"collection_id": str(collection.collection_id)})


def count(db: Session, destination: Destination, schema: str, table: str) -> Optional[PlatformJob]:
    return _add(db, COUNT, destination.bank_id, f"{destination.destination_id}:{schema}.{table}", {"schema": schema, "table": table},
                destination_id=destination.destination_id)


def leaks(db: Session, store: SearchOutsideStore) -> Optional[PlatformJob]:
    return _add(db, LEAKS, store.bank_id, str(store.store_id), {"store_id": str(store.store_id)})


def reload(db: Session, destination: Destination, change_id: UUID, wait: timedelta) -> Optional[PlatformJob]:
    return _add(db, RELOAD, destination.bank_id, str(change_id), {"change_id": str(change_id)}, max_attempts=5,
                destination_id=destination.destination_id, not_before=datetime.now(timezone.utc) + wait)


def remove(db: Session, destination: Destination, copy: str, index: str, tables: List[List[str]], wait: timedelta) -> Optional[PlatformJob]:
    return _add(db, REMOVE, destination.bank_id, f"{destination.destination_id}:{copy}",
                {"copy": copy, "index": index, "tables": tables}, max_attempts=5,
                destination_id=destination.destination_id, not_before=datetime.now(timezone.utc) + wait)


def release(db: Session, destination: Destination, connection: Connection, letter: str, wait: timedelta) -> Optional[PlatformJob]:
    """Sends a held document again, once the writer knows that it may."""
    return _add(db, RELEASE, destination.bank_id, f"{connection.connection_id}:{letter}", {"connection_id": str(connection.connection_id), "letter": letter},
                max_attempts=5, destination_id=destination.destination_id, connection_id=connection.connection_id,
                not_before=datetime.now(timezone.utc) + wait)


def latest(db: Session, kind: str, limit: int = 1, **payload: str) -> List[PlatformJob]:
    """The newest jobs with this payload, the last one first."""
    query = db.query(PlatformJob).filter(PlatformJob.kind == kind)
    for key, value in payload.items():
        query = query.filter(PlatformJob.payload[key].astext == value)
    return query.order_by(PlatformJob.created_at.desc()).limit(limit).all()


def counts(db: Session, destination_id: UUID, schema: str, table: str, limit: int = 1) -> List[PlatformJob]:
    return (db.query(PlatformJob).filter(PlatformJob.kind == COUNT, PlatformJob.destination_id == destination_id,
                                         PlatformJob.payload["schema"].astext == schema, PlatformJob.payload["table"].astext == table)
            .order_by(PlatformJob.created_at.desc()).limit(limit).all())


# ---------------------------------------------------------------- what the service asks when a job starts

def running(db: Session, job_id: UUID, kind: str) -> PlatformJob:
    job = db.query(PlatformJob).filter(PlatformJob.job_id == job_id, PlatformJob.kind == kind, PlatformJob.status == "running").first()
    if job is None:
        raise Gone("There is no such running job")
    return job


def _destination(db: Session, destination_id: UUID) -> Destination:
    found = search_collections.destination_of(db, destination_id)
    if found is None:
        raise Gone("The vector store was removed")
    return found


def _collection(db: Session, collection_id: Any) -> Dict[str, Any]:
    row = db.get(SearchCollection, UUID(str(collection_id)))
    if row is None:
        raise Gone("The collection was removed")
    return search_collections.for_service(_destination(db, row.destination_id), row.dest_schema, row.dest_table, row)


def for_quality(db: Session, job_id: UUID) -> Dict[str, Any]:
    collection_id = running(db, job_id, QUALITY).payload["collection_id"]
    questions = db.query(SearchQuestion).filter(SearchQuestion.collection_id == collection_id).order_by(SearchQuestion.created_at)
    return {**_collection(db, collection_id),
            "questions": [{"question_id": str(q.question_id), "question": q.question, "email": q.email or "",
                           "groups": q.groups, "documents": q.documents} for q in questions]}


def for_count(db: Session, job_id: UUID) -> Dict[str, Any]:
    job = running(db, job_id, COUNT)
    return search_collections.for_service(_destination(db, job.destination_id), job.payload["schema"], job.payload["table"])


def for_scan(db: Session, job_id: UUID) -> Dict[str, Any]:
    store = db.get(SearchOutsideStore, UUID(running(db, job_id, LEAKS).payload["store_id"]))
    if store is None:
        raise Gone("The store was removed")
    return {"connector_type": store.connector_type, "settings": connect_settings.unseal(store.settings), "mapping": store.mapping,
            "most": store.most, "compare": _collection(db, store.compare_id) if store.compare_id else None}


def for_removal(db: Session, job_id: UUID) -> Dict[str, Any]:
    job = running(db, job_id, REMOVE)
    destination = _destination(db, job.destination_id)
    return {"connector_type": search_collections.kind_of(destination),
            "settings": connect_settings.unseal(connect_settings.of(destination.connection_config)),
            "copy": job.payload["copy"], "index": job.payload["index"], "tables": job.payload["tables"]}
