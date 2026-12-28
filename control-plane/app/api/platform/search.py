"""AI search: collections, the log of questions, the quality check, and the search service's own routes.

The change of a model and the scan of other stores are in ``search_stores.py``.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from redis.exceptions import RedisError
from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session, joinedload

from app.api.platform.deps import actor, scoped, scoped_part, worker_token
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.config import settings
from app.database import get_db
from app.models.platform import PlatformJob
from app.models.search import SearchCollection, SearchQuery, SearchQuestion
from app.models.source_destination import Destination
from app.schemas.search import (
    CollectionIn, CollectionOut, CollectionPatch, ConnectionRef, QueriesIn, QueryOut, QuestionIn, QuestionOut, RunOut, TableOut, TryIn, TryOut,
)
from app.services.audit_log import record_audit
from app.services.platform import connect_settings, evidence, search_collections, search_held, search_jobs, search_model

router = APIRouter()
internal = APIRouter(dependencies=[Depends(worker_token)])
can_write = require_permission("platform:write")


def destinations(db: Session, user: CurrentUser) -> List[Destination]:
    """The caller's vector stores. Destinations belong to a part of a customer, like on their own page."""
    query = scoped_part(db.query(Destination).options(joinedload(Destination.connector_definition)), Destination, user)
    rows = query.filter(Destination.is_deleted.is_(False)).order_by(Destination.destination_name).all()
    return [d for d in rows if search_collections.is_vector_store(d)]


def destination(db: Session, destination_id: UUID, user: CurrentUser) -> Destination:
    found = next((d for d in destinations(db, user) if d.destination_id == destination_id), None)
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="There is no such vector store")
    return found


def collection(db: Session, collection_id: UUID, user: CurrentUser) -> SearchCollection:
    row = scoped(db.query(SearchCollection), SearchCollection, user).filter(SearchCollection.collection_id == collection_id).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="There is no such collection")
    destination(db, row.destination_id, user)
    return row


def save(db: Session, taken: str) -> None:
    try:
        db.commit()
    except IntegrityError as exc:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail=taken) from exc


def started(db: Session, job: Optional[PlatformJob]) -> RunOut:
    if job is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This is running already")
    db.commit()
    db.refresh(job)
    return RunOut.model_validate(job)


@router.get("/tables", response_model=List[TableOut], summary="Tables of vector stores that can become collections")
def list_tables(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    stores = destinations(db, user)
    used = {(c.destination_id, c.dest_schema, c.dest_table): c.collection_id
            for c in scoped(db.query(SearchCollection), SearchCollection, user)}
    found = search_collections.tables_of(db, stores)
    return [TableOut(destination_id=d.destination_id, destination_name=d.destination_name, connector_type=search_collections.kind_of(d),
                     dest_schema=t.schema, dest_table=t.table, helper=t.helper,
                     connections=[ConnectionRef(id=c.connection_id, name=c.connection_name, status=c.status) for c in t.connections],
                     collection_id=used.get((d.destination_id, t.schema, t.table)))
            for d in stores for t in found[d.destination_id]]


def _outs(db: Session, user: CurrentUser, rows: List[SearchCollection]) -> List[CollectionOut]:
    stores = {d.destination_id: d for d in destinations(db, user)}
    rows = [r for r in rows if r.destination_id in stores]
    tables = search_collections.tables_of(db, [stores[i] for i in {r.destination_id for r in rows}])
    week = datetime.now(timezone.utc) - timedelta(days=7)
    asked = {i: (n, held) for i, n, held in db.query(
        SearchQuery.collection_id, func.count(), func.sum(SearchQuery.held_back)).filter(
        SearchQuery.collection_id.in_([r.collection_id for r in rows]), SearchQuery.asked_at >= week).group_by(SearchQuery.collection_id)}
    out = []
    for r in rows:
        d = stores[r.destination_id]
        n, held = asked.get(r.collection_id, (0, 0))
        out.append(CollectionOut(
            **{k: getattr(r, k) for k in ("collection_id", "name", "description", "destination_id", "dest_schema", "dest_table",
                                          "enabled", "log_questions", "per_minute")},
            destination_name=d.destination_name, connector_type=search_collections.kind_of(d),
            problem=search_collections.why_not(r, d, tables[r.destination_id]),
            changing=bool((connect_settings.of(d.connection_config) or {}).get("change_model")), questions_7d=n, held_back_7d=held or 0))
    return out


@router.get("/collections", response_model=List[CollectionOut])
def list_collections(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    return _outs(db, user, scoped(db.query(SearchCollection), SearchCollection, user).order_by(func.lower(SearchCollection.name)).all())


@router.post("/collections", response_model=CollectionOut, status_code=status.HTTP_201_CREATED)
def create_collection(body: CollectionIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    dest = destination(db, body.destination_id, user)
    table = next((t for t in search_collections.tables_of(db, [dest])[dest.destination_id]
                  if (t.schema, t.table) == (body.dest_schema, body.dest_table)), None)
    if table is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="No connection writes this table into the store")
    if table.helper:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="This table holds rights or people, not documents")
    row = SearchCollection(**body.model_dump(), bank_id=dest.bank_id, sub_tenant_id=dest.sub_tenant_id, created_by=user.user_id)
    db.add(row)
    try:
        db.flush()
    except IntegrityError as exc:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This name or this table is a collection already") from exc
    _note(db, row, user, "created", body.model_dump(mode="json", exclude={"description"}))
    db.commit()
    return _outs(db, user, [row])[0]


def _note(db: Session, row: SearchCollection, user: CurrentUser, what: str, body: Dict[str, Any]) -> None:
    evidence.append(db, bank_id=row.bank_id, actor=actor(user), kind=f"search.collection.{what}", subject=str(row.collection_id), body=body)


@router.patch("/collections/{collection_id}", response_model=CollectionOut)
def update_collection(collection_id: UUID, body: CollectionPatch, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = collection(db, collection_id, user)
    changes = body.model_dump(exclude_unset=True, exclude_none=True)
    for key, value in changes.items():
        setattr(row, key, value)
    _note(db, row, user, "changed", {k: v for k, v in changes.items() if k != "description"})
    save(db, "This name is in use already")
    return _outs(db, user, [row])[0]


@router.delete("/collections/{collection_id}", status_code=status.HTTP_204_NO_CONTENT,
               summary="Stop searching a table. The store and the log keep what they have")
def delete_collection(collection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    row = collection(db, collection_id, user)
    _note(db, row, user, "removed", {"name": row.name})
    db.delete(row)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.post("/collections/{collection_id}/try", response_model=TryOut, summary="Which documents a person would find")
def try_collection(collection_id: UUID, body: TryIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = collection(db, collection_id, user)
    asked = {"collection": search_collections.for_service(destination(db, row.destination_id, user), row.dest_schema, row.dest_table, row),
             **body.model_dump(), "email": body.email or ""}
    # Somebody sees here what another person may find, so it leaves a trace.
    record_audit(db, "search.try", user=user, resource_type="search_collection", resource_id=str(collection_id),
                 details={"as_somebody": bool(body.email or body.groups)})
    try:
        answer = httpx.post(f"{settings.SEARCH_URL.rstrip('/')}/internal/try", json=asked, timeout=45.0,
                            headers={"X-Worker-Token": settings.WORKER_SHARED_SECRET})
        out = answer.json()
    except (httpx.HTTPError, ValueError) as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="The search service did not answer. Check that it is running.") from exc
    if answer.status_code in (400, 422):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(out.get("error") or "The search was refused"))
    if answer.status_code != 200:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=f"The search service answered with status {answer.status_code}.")
    return out


# ---------------------------------------------------------------- numbers and quality

@router.post("/collections/{collection_id}/count", response_model=RunOut, status_code=status.HTTP_202_ACCEPTED)
def count_collection(collection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = collection(db, collection_id, user)
    return started(db, search_jobs.count(db, destination(db, row.destination_id, user), row.dest_schema, row.dest_table))


@router.get("/collections/{collection_id}/counts", response_model=List[RunOut])
def list_counts(collection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    row = collection(db, collection_id, user)
    return search_jobs.counts(db, row.destination_id, row.dest_schema, row.dest_table)


@router.get("/collections/{collection_id}/questions", response_model=List[QuestionOut])
def list_questions(collection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    collection(db, collection_id, user)
    return db.query(SearchQuestion).filter(SearchQuestion.collection_id == collection_id).order_by(SearchQuestion.created_at).all()


@router.post("/collections/{collection_id}/questions", response_model=QuestionOut, status_code=status.HTTP_201_CREATED)
def add_question(collection_id: UUID, body: QuestionIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = collection(db, collection_id, user)
    if db.query(SearchQuestion).filter(SearchQuestion.collection_id == collection_id).count() >= 200:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="A collection can have 200 questions")
    question = SearchQuestion(collection_id=collection_id, **body.model_dump(), bank_id=row.bank_id, sub_tenant_id=row.sub_tenant_id,
                              created_by=user.user_id)
    db.add(question)
    db.commit()
    db.refresh(question)
    return question


@router.delete("/collections/{collection_id}/questions/{question_id}", status_code=status.HTTP_204_NO_CONTENT)
def delete_question(collection_id: UUID, question_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(can_write)) -> Response:
    collection(db, collection_id, user)
    db.query(SearchQuestion).filter(SearchQuestion.collection_id == collection_id, SearchQuestion.question_id == question_id).delete()
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.post("/collections/{collection_id}/quality", response_model=RunOut, status_code=status.HTTP_202_ACCEPTED)
def run_quality(collection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = collection(db, collection_id, user)
    if db.query(SearchQuestion).filter(SearchQuestion.collection_id == collection_id).first() is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Add a question first")
    return started(db, search_jobs.quality(db, row))


@router.get("/collections/{collection_id}/quality", response_model=List[RunOut], summary="The last runs, the newest first")
def list_quality(collection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    collection(db, collection_id, user)
    return search_jobs.latest(db, search_jobs.QUALITY, 20, collection_id=str(collection_id))


@router.get("/queries", response_model=List[QueryOut], summary="Who asked, and how much was held back")
def list_queries(collection_id: Optional[UUID] = None, before: Optional[int] = None, limit: int = Query(50, ge=1, le=500),
                 db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    query = scoped_part(db.query(SearchQuery), SearchQuery, user)
    if collection_id:
        query = query.filter(SearchQuery.collection_id == collection_id)
    if before:
        query = query.filter(SearchQuery.search_query_id < before)
    return query.order_by(SearchQuery.search_query_id.desc()).limit(limit).all()


# ---------------------------------------------------------------- for the search service

@internal.get("/collections", summary="Every collection that can be searched now, with the settings of its store")
def collections_to_serve(bank_id: Optional[UUID] = None, db: Session = Depends(get_db)) -> List[Dict[str, Any]]:
    return search_collections.served(db, bank_id)


@internal.post("/queries", status_code=status.HTTP_204_NO_CONTENT)
def save_queries(body: QueriesIn, db: Session = Depends(get_db)) -> Response:
    ids = {q.collection_id for q in body.queries}
    known = {c.collection_id: c for c in db.query(SearchCollection).filter(SearchCollection.collection_id.in_(ids))}
    rows = []
    for q in body.queries:
        c = known.get(q.collection_id)
        rows.append({**q.model_dump(), "bank_id": body.bank_id, "sub_tenant_id": c.sub_tenant_id if c else None,
                     "collection_name": c.name if c else "", "who": q.who.replace("\x00", "")[:255],
                     "on_behalf_of": q.on_behalf_of.replace("\x00", "")[:255] or None,
                     "question": (q.question or "").replace("\x00", "") or None})
    if rows:
        db.execute(pg_insert(SearchQuery).values(rows).on_conflict_do_nothing(index_elements=["event_id"]))
    old = datetime.now(timezone.utc) - timedelta(days=settings.SEARCH_LOG_DAYS)
    db.query(SearchQuery).filter(SearchQuery.bank_id.is_(None) if body.bank_id is None else SearchQuery.bank_id == body.bank_id,
                                 SearchQuery.asked_at < old).delete(synchronize_session=False)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


_ASKED = {"quality": search_jobs.for_quality, "collection": search_jobs.for_count, "scan": search_jobs.for_scan,
          "removal": search_jobs.for_removal}


@internal.get("/jobs/{job_id}/{what}", summary="What a running job needs, passwords included")
def job_input(job_id: UUID, what: str, db: Session = Depends(get_db)) -> Dict[str, Any]:
    if what not in _ASKED:
        raise HTTPException(status.HTTP_404_NOT_FOUND)
    try:
        return _ASKED[what](db, job_id)
    except search_jobs.Gone as exc:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=str(exc)) from exc


@internal.post("/jobs/{job_id}/reload", summary="Load the tables again, for the second copy")
def reload_tables(job_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    try:
        out = search_model.load(db, search_jobs.running(db, job_id, search_jobs.RELOAD))
    except search_jobs.Gone as exc:
        db.rollback()
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=str(exc)) from exc
    db.commit()
    return out


@internal.post("/jobs/{job_id}/release", summary="Send a document again that a person let through")
def release_held(job_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    try:
        return search_held.send_again(search_jobs.running(db, job_id, search_jobs.RELEASE))
    except search_jobs.Gone as exc:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=str(exc)) from exc
    except RedisError as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="Redis does not answer") from exc
