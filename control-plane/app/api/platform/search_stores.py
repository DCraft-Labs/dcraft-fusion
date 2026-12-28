"""AI search: a new embedding model without a gap, and the scan of stores that somebody else filled."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, scoped_part
from app.api.platform.search import can_write, collection, destination, destinations, save, started
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.connectors import Connector, vectors
from app.database import get_db
from app.models.search import SearchModelChange, SearchOutsideStore
from app.models.source_destination import Destination
from app.schemas.search import ChangeOut, MeasuredOut, ModelOut, NewModel, ReloadOut, RunOut, StoreIn, StoreOut, StorePatch, SwitchIn, TableCount
from app.services.audit_log import record_audit
from app.services.platform import connect_settings, evidence, search_collections, search_jobs, search_model, search_quality

router = APIRouter()
can_change = require_permission("destinations:update")
can_add = require_permission("destinations:create")


# ---------------------------------------------------------------- the model

def _model(db: Session, row: Destination) -> ModelOut:
    stored = connect_settings.of(row.connection_config) or {}
    changes = (db.query(SearchModelChange).filter(SearchModelChange.destination_id == row.destination_id)
               .order_by(SearchModelChange.created_at.desc()).limit(10).all())
    change = next((c for c in changes if c.ended_at is None), None)
    reload = search_jobs.latest(db, search_jobs.RELOAD, change_id=str(change.change_id)) if change else []
    counts = []
    for t in search_model.tables(db, row):
        last = search_jobs.counts(db, row.destination_id, t.schema, t.table)
        counts.append(TableCount(dest_schema=t.schema, dest_table=t.table, last=RunOut.model_validate(last[0]) if last else None))
    measured = []
    for c in search_quality.asked_collections(db, row):
        run = search_quality.last_run(db, c)
        measured.append(MeasuredOut(collection_id=c.collection_id, name=c.name, last=RunOut.model_validate(run) if run else None))
    current = {k: v for k, v in connect_settings.hide(stored).items() if k in search_model.PER_COPY and k != "copy"}
    return ModelOut(
        destination_id=row.destination_id, destination_name=row.destination_name, connector_type=search_collections.kind_of(row),
        current=current, change=ChangeOut.model_validate(change) if change else None,
        against=search_model.missing(db, row, change) if change else [], reload=RunOut.model_validate(reload[0]) if reload else None,
        would_reload=[ReloadOut(**r) for r in search_model.reloads(db, row)], tables=counts, measured=measured,
        past=[ChangeOut.model_validate(c) for c in changes if c.ended_at is not None])


@router.get("/models", response_model=List[ModelOut], summary="The embedding model of every vector store")
def list_models(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    return [_model(db, d) for d in destinations(db, user)]


@router.get("/models/{destination_id}", response_model=ModelOut)
def get_model(destination_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    return _model(db, destination(db, destination_id, user))


def _step(db: Session, destination_id: UUID, user: CurrentUser, name: str, do) -> ModelOut:
    row = destination(db, destination_id, user)
    try:
        do(row)
    except (search_model.Refused, connect_settings.Invalid) as exc:
        db.rollback()
        code = status.HTTP_409_CONFLICT if isinstance(exc, search_model.Refused) else status.HTTP_422_UNPROCESSABLE_ENTITY
        raise HTTPException(code, detail=str(exc)) from exc
    except connect_settings.Unavailable as exc:
        db.rollback()
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc)) from exc
    save(db, "The model of this store is being changed already")
    record_audit(db, f"search.model.{name}", user=user, resource_type="destination", resource_id=str(destination_id))
    return _model(db, destination(db, destination_id, user))


@router.post("/models/{destination_id}/change", response_model=ModelOut, status_code=status.HTTP_201_CREATED,
             summary="Write a second copy with another model beside the one in use")
def start_change(destination_id: UUID, body: NewModel, db: Session = Depends(get_db), user: CurrentUser = Depends(can_change)):
    return _step(db, destination_id, user, "start", lambda d: search_model.start(db, d, body.model_dump(), actor(user), user.user_id))


@router.post("/models/{destination_id}/reload", response_model=ModelOut, summary="Load the tables again for the second copy")
def reload_change(destination_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_change)):
    return _step(db, destination_id, user, "reload", lambda d: search_model.load_again(db, d, actor(user)))


@router.post("/models/{destination_id}/compare", response_model=ModelOut, status_code=status.HTTP_202_ACCEPTED,
             summary="Count what the second copy does not have yet")
def compare_change(destination_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_change)):
    return _step(db, destination_id, user, "compare", lambda d: search_model.compare(db, d))


@router.post("/models/{destination_id}/switch", response_model=ModelOut, summary="Search with the other copy. Again: back to the first")
def switch_change(destination_id: UUID, body: SwitchIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_change)):
    return _step(db, destination_id, user, "switch", lambda d: search_model.switch(db, d, body.anyway, actor(user)))


@router.post("/models/{destination_id}/end", response_model=ModelOut, summary="Remove the copy that is not searched")
def end_change(destination_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_change)):
    return _step(db, destination_id, user, "end", lambda d: search_model.end(db, d, actor(user)))


# ---------------------------------------------------------------- stores that somebody else filled

def _connector(kind: str) -> Connector:
    found = next((c for c in vectors.READ_ONLY if c.connector_type == kind), None)
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This kind of store cannot be scanned")
    return found


def _sealed(kind: str, given: Dict[str, Any], before: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    try:
        return connect_settings.seal(_connector(kind), given, before)
    except connect_settings.Invalid as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc


def _store(db: Session, store_id: UUID, user: CurrentUser) -> SearchOutsideStore:
    found = scoped_part(db.query(SearchOutsideStore), SearchOutsideStore, user).filter(SearchOutsideStore.store_id == store_id).first()
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="There is no such store")
    return found


def _out(db: Session, row: SearchOutsideStore) -> StoreOut:
    last = search_jobs.latest(db, search_jobs.LEAKS, store_id=str(row.store_id))
    return StoreOut(**{k: getattr(row, k) for k in ("store_id", "name", "connector_type", "mapping", "most", "compare_id")},
                    settings=connect_settings.hide(row.settings), last=RunOut.model_validate(last[0]) if last else None)


def _check(db: Session, row: SearchOutsideStore, user: CurrentUser) -> None:
    where = row.mapping
    missing = "id_field" if row.connector_type == "pgvector" and not where["id_field"] else \
        "collection" if row.connector_type != "pinecone" and not where["collection"] else None
    if missing:
        name = {"id_field": "the column with the ID", "collection": "the name of the table, collection or index"}[missing]
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"Enter {name}")
    if row.compare_id:
        collection(db, row.compare_id, user)
        if not where["document_field"]:
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Enter the field that names the source document, to compare it with a collection")


@router.get("/outside/types", response_model=List[Connector], summary="What it takes to read each kind of store")
def list_outside_types(_user: CurrentUser = Depends(get_current_user)):
    return vectors.READ_ONLY


@router.get("/outside", response_model=List[StoreOut])
def list_stores(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    query = scoped_part(db.query(SearchOutsideStore), SearchOutsideStore, user)
    return [_out(db, r) for r in query.order_by(SearchOutsideStore.name)]


@router.post("/outside", response_model=StoreOut, status_code=status.HTTP_201_CREATED)
def add_store(body: StoreIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write),
              _adds: CurrentUser = Depends(can_add)):
    row = SearchOutsideStore(name=body.name, connector_type=body.connector_type, settings=_sealed(body.connector_type, body.settings),
                             mapping=body.mapping.model_dump(by_alias=True), most=body.most, compare_id=body.compare_id,
                             bank_id=user.bank_id, sub_tenant_id=user.sub_tenant_id, created_by=user.user_id)
    _check(db, row, user)
    db.add(row)
    save(db, "This name is in use already")
    record_audit(db, "search.outside.create", user=user, resource_type="search_outside_store", resource_id=str(row.store_id))
    return _out(db, row)


@router.patch("/outside/{store_id}", response_model=StoreOut)
def change_store(store_id: UUID, body: StorePatch, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write),
                 _adds: CurrentUser = Depends(can_add)):
    row = _store(db, store_id, user)
    given = body.model_dump(exclude_unset=True, by_alias=True)
    if body.settings is not None:
        row.settings = _sealed(row.connector_type, body.settings, row.settings)
    for key in ("name", "mapping", "most"):
        if given.get(key) is not None:
            setattr(row, key, given[key])
    if "compare_id" in given:
        row.compare_id = given["compare_id"]
    with db.no_autoflush:
        _check(db, row, user)
    save(db, "This name is in use already")
    record_audit(db, "search.outside.update", user=user, resource_type="search_outside_store", resource_id=str(store_id))
    return _out(db, row)


@router.delete("/outside/{store_id}", status_code=status.HTTP_204_NO_CONTENT, summary="Forget a store. Nothing in it changes")
def forget_store(store_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    db.delete(_store(db, store_id, user))
    db.commit()
    record_audit(db, "search.outside.delete", user=user, resource_type="search_outside_store", resource_id=str(store_id))
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.post("/outside/{store_id}/scan", response_model=RunOut, status_code=status.HTTP_202_ACCEPTED)
def scan_store(store_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = _store(db, store_id, user)
    out = started(db, search_jobs.leaks(db, row))
    evidence.append(db, bank_id=row.bank_id, actor=actor(user), kind="search.leak_scan", subject=str(store_id), body={"job_id": str(out.job_id)})
    db.commit()
    return out


@router.get("/outside/{store_id}/scans", response_model=List[RunOut], summary="Earlier reports, the newest first")
def list_scans(store_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    _store(db, store_id, user)
    return search_jobs.latest(db, search_jobs.LEAKS, 20, store_id=str(store_id))
