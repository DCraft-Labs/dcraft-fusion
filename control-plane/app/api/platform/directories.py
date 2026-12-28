"""Directories (Okta, Microsoft Entra) for access rules, and how fast rights arrive."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Callable, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.api.platform import connect
from app.api.platform.deps import scoped_part, worker_token
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.connector import ConnectorDefinition
from app.models.directory import Directory
from app.models.source_destination import Source
from app.services.audit_log import record_audit
from app.services.platform import access_alerts, connect_settings, directories, rights_delay

router = APIRouter()
internal = APIRouter(dependencies=[Depends(worker_token)])


class DirectoryOut(BaseModel):
    source_id: UUID
    name: str
    connector_type: str
    used: bool  # its groups count for access rules
    usable: bool = False  # false while used: they count for nobody, because the last reading is too old
    as_of: Optional[datetime] = None
    stale_after_seconds: int
    people: int = 0
    groups: int = 0
    groups_hidden: int = 0
    worst_seconds: Optional[float] = None
    error: Optional[str] = None


class UseIn(BaseModel):
    used: bool


class WhoIn(BaseModel):
    email: str = Field(min_length=3, max_length=320)


class PersonIn(BaseModel):
    id: str = Field(min_length=1, max_length=255)
    email: str = Field(min_length=1, max_length=320)
    groups: List[str]


class RunIn(BaseModel):
    run: str = Field(min_length=8, max_length=64)  # one per start of a reading


class PeopleIn(RunIn):
    gone: List[str] = Field(max_length=1000)
    people: List[PersonIn] = Field(max_length=1000)
    mark: Optional[datetime] = None


class DoneIn(RunIn):
    mark: datetime
    whole: bool
    people: int
    groups: int
    groups_hidden: int
    worst_seconds: float


class FailedIn(RunIn):
    reason: str


def _out(source: Source, directory: Optional[Directory]) -> DirectoryOut:
    out = DirectoryOut(source_id=source.source_id, name=source.source_name, used=directory is not None,
                       connector_type=source.connector_definition.connector_type.lower(),
                       stale_after_seconds=int(directories.stale_after(source).total_seconds()))
    if directory is not None:
        for key in ("as_of", "people", "groups", "groups_hidden", "worst_seconds", "error"):
            setattr(out, key, getattr(directory, key))
        out.usable = directories.usable(directory, source)
    return out


def _directory(db: Session, source_id: UUID, user: CurrentUser) -> Source:
    source, _ = connect._mine(db, "source", source_id, user)
    if source.connector_definition.connector_type.lower() not in directories.KINDS:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This source is not a directory of people and groups")
    return source


@router.get("/directories", response_model=List[DirectoryOut], summary="Every Okta and Entra source, and whether its groups count")
def list_directories(db: Session = Depends(get_db), user: CurrentUser = Depends(require_permission("sources:read"))) -> List[DirectoryOut]:
    query = (scoped_part(db.query(Source, Directory), Source, user).join(Source.connector_definition)
             .outerjoin(Directory, Directory.source_id == Source.source_id)
             .filter(Source.is_deleted.is_(False), ConnectorDefinition.connector_type.in_(directories.KINDS)))
    return [_out(s, d) for s, d in query.order_by(Source.source_name) if connect_settings.of(s.config) is not None]


@router.put("/directories/{source_id}", response_model=DirectoryOut, summary="Use its groups for access rules, or stop that")
def use_directory(source_id: UUID, payload: UseIn, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(require_permission("platform:write"))) -> DirectoryOut:
    source = _directory(db, source_id, user)
    if payload.used:
        db.execute(insert(Directory).values(source_id=source_id, bank_id=source.bank_id, created_by=user.user_id)
                   .on_conflict_do_nothing(index_elements=["source_id"]))
    else:  # the copy of its people goes with it
        db.query(Directory).filter(Directory.source_id == source_id).delete(synchronize_session=False)
        access_alerts.close(db, directories.ALERT, str(source_id), "The directory is not used for access rules any more")
    db.commit()
    record_audit(db, "directory.use" if payload.used else "directory.stop", user=user, resource_type="source",
                 resource_id=str(source_id), details={"name": source.source_name})
    return _out(source, db.get(Directory, source_id))


@router.post("/directories/{source_id}/who", summary="The groups that count for one mail address")
def who(source_id: UUID, payload: WhoIn, db: Session = Depends(get_db),
        user: CurrentUser = Depends(require_permission("sources:update"))) -> Dict[str, Any]:
    _directory(db, source_id, user)
    groups = directories.groups_of(db, source_id, payload.email)
    return {"known": groups is not None, "groups": groups or []}


@router.get("/sources/{source_id}/rights", summary="How long it takes until a removed right is gone")
def rights(source_id: UUID, db: Session = Depends(get_db),
           user: CurrentUser = Depends(require_permission("sources:read"))) -> Dict[str, Any]:
    source, _ = connect._mine(db, "source", source_id, user)
    return rights_delay.of(db, source_id, source.connector_definition.connector_type.lower())


# ---------------------------------------------------------------- for the connect service

@internal.get("", summary="Directories to read, secrets included")
def to_read(db: Session = Depends(get_db)) -> List[Dict[str, Any]]:
    return [{"source_id": str(s.source_id), "connector_type": s.connector_definition.connector_type.lower(),
             "settings": connect_settings.unseal(connect_settings.of(s.config))}
            for _, s in directories.in_use(db) if connect_settings.of(s.config) is not None]


def _finish(db: Session, work: Callable[[], bool]) -> Response:
    try:
        known = work()
    except directories.Taken:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Another connect service reads this directory")
    if not known:
        db.rollback()
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This directory is not used for access rules")
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@internal.post("/{source_id}/hold", status_code=status.HTTP_204_NO_CONTENT, summary="May this run read the directory? Also its sign of life")
def hold(source_id: UUID, payload: RunIn, db: Session = Depends(get_db)) -> Response:
    def work() -> bool:
        mine = directories.hold(db, source_id, payload.run)
        if mine is False:
            raise directories.Taken()
        return bool(mine)
    return _finish(db, work)


@internal.post("/{source_id}/release", status_code=status.HTTP_204_NO_CONTENT)
def release(source_id: UUID, payload: RunIn, db: Session = Depends(get_db)) -> Response:
    return _finish(db, lambda: directories.release(db, source_id, payload.run))


@internal.post("/{source_id}/people", status_code=status.HTTP_204_NO_CONTENT)
def put_people(source_id: UUID, payload: PeopleIn, db: Session = Depends(get_db)) -> Response:
    if payload.people and payload.mark is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="mark is missing")
    return _finish(db, lambda: directories.store(db, source_id, payload.run, payload.gone, [p.model_dump() for p in payload.people], payload.mark))


@internal.post("/{source_id}/done", status_code=status.HTTP_204_NO_CONTENT)
def finished(source_id: UUID, payload: DoneIn, db: Session = Depends(get_db)) -> Response:
    return _finish(db, lambda: directories.done(db, source_id, **payload.model_dump()))


@internal.post("/{source_id}/failed", status_code=status.HTTP_204_NO_CONTENT)
def not_read(source_id: UUID, payload: FailedIn, db: Session = Depends(get_db)) -> Response:
    return _finish(db, lambda: directories.failed(db, source_id, payload.run, payload.reason))
