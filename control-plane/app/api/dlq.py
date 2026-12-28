"""Changes and loads that could not be written: see them, try them again, or drop them.

Every writer sets changes aside that it could not use, and the transform worker also pieces of a first
load. The rows are never returned.
"""
from typing import Any, Dict, List, NamedTuple, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import BaseModel, Field, model_validator
from redis.exceptions import RedisError
from sqlalchemy.orm import Session

from app.api.connections import _get_connection_by_id
from app.api.platform.deps import actor
from app.auth.dependencies import require_permission
from app.auth.scope import of_part
from app.database import get_db
from app.models.auth import User
from app.models.connection import Connection
from app.services import load_dead_letters as loads
from app.services.platform import connect_letters, evidence, upkeep_dead_letters, upkeep_destinations

router = APIRouter()
can_read = require_permission("connections:read")
can_change = require_permission("connections:update")


class ConnectionCount(BaseModel):
    connection_id: UUID
    connection_name: str
    changes: int
    loads: int


class Overview(BaseModel):
    total: int
    connections: List[ConnectionCount]


class ChangeGroup(BaseModel):
    table_ref: Optional[str]
    reason: str
    count: int
    needs_force: int = Field(description="Messages whose rows may have changed again since")
    not_usable: int = Field(0, description="Messages that cannot be sent again: load the table again")
    first_at: str
    last_at: str


class OneChange(BaseModel):
    id: str
    table_ref: Optional[str]
    reason: str
    at: str
    rows: int
    needs_force: bool
    usable: bool


class FailedLoad(BaseModel):
    task_id: str
    table: Optional[str]
    reason: str
    at: Optional[str]
    can_retry: bool


class Detail(BaseModel):
    connection_id: UUID
    connection_name: str
    writer: str = Field(description="Who set the changes aside, in words")
    can_list: bool = Field(description="The messages can be listed and sent again one by one")
    changes_total: int
    changes_complete: bool = Field(description="False: too many to look at, so the groups count only the oldest")
    changes: List[ChangeGroup]
    loads: List[FailedLoad]


class Choice(BaseModel):
    table_ref: Optional[str] = Field(None, max_length=255)
    reason: Optional[str] = Field(None, max_length=4000)
    id: Optional[str] = Field(None, pattern=r"^\d{1,20}-\d{1,20}$", description="One message, from the list of messages")
    all: bool = False

    @model_validator(mode="after")
    def _chosen(self) -> "Choice":
        if [self.all, self.id is not None, self.table_ref is not None or self.reason is not None].count(True) != 1:
            raise ValueError("give an id, or a table_ref or a reason, or set all, but only one of these")
        return self


class ReplayChoice(Choice):
    force: bool = False  # old values can then replace newer ones


class DiscardChoice(Choice):
    why: str = Field(min_length=3, max_length=500, description="Kept in the evidence log")


class Replayed(BaseModel):
    queued: int
    needs_force: int


class Discarded(BaseModel):
    discarded: int
    left: int


def _no_redis() -> HTTPException:
    return HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, "The queue server does not answer. Try again shortly.")


class Writer(NamedTuple):
    kind: str  # lake | connect | postgres
    name: str


def _writer(conn: Connection) -> Writer:
    dest = conn.destination
    kind = (dest.connector_definition.connector_type or "").lower() if dest is not None and dest.connector_definition else ""
    if dest is not None and upkeep_destinations.is_lake(dest):
        return Writer("lake", "lake writer")
    if kind in ("postgres", "postgresql"):
        return Writer("postgres", "PostgreSQL writer")
    return Writer("connect", "connector service")


def _no_single() -> HTTPException:
    return HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, "The lake writer sends messages again by table or by reason, not one by one")


def _note(db: Session, conn: Connection, user: User, body: Dict[str, Any]) -> None:
    """Written before the work: Redis is not part of the transaction, and dropping cannot be undone."""
    evidence.append(db, bank_id=conn.bank_id, actor=actor(user), kind="dead_letters",
                    subject=str(conn.connection_id), body=body)
    db.commit()


def _about(choice: Choice, action: str, **more: Any) -> Dict[str, Any]:
    return {"action": action, "table_ref": choice.table_ref, "by_reason": choice.reason is not None, **({"id": choice.id} if choice.id else {}), **more}


@router.get("", response_model=Overview)
def overview(db: Session = Depends(get_db), user: User = Depends(can_read)):
    rows = db.query(Connection.connection_id, Connection.connection_name).filter(
        of_part(Connection, user), Connection.is_deleted.is_(False)).order_by(Connection.connection_name).all()
    try:
        failed_loads = loads.counts()
        with loads.connect() as client, client.pipeline(transaction=False) as pipe:
            for row in rows:
                pipe.xlen(f"fusion:sink:dead:{row.connection_id}")
                pipe.xlen(connect_letters.dead_key(row.connection_id))
            counts = pipe.execute()
            changes = [lake + other for lake, other in zip(counts[::2], counts[1::2])]
    except RedisError:
        raise _no_redis()
    found = [ConnectionCount(connection_id=row.connection_id, connection_name=row.connection_name, changes=count,
                             loads=failed_loads.get(str(row.connection_id), 0)) for row, count in zip(rows, changes)]
    found = [c for c in found if c.changes or c.loads]
    return Overview(total=sum(c.changes + c.loads for c in found), connections=found)


@router.get("/{connection_id}", response_model=Detail)
def detail(connection_id: UUID, db: Session = Depends(get_db), user: User = Depends(can_read)):
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    writer = _writer(conn)
    try:
        changes = (upkeep_dead_letters if writer.kind == "lake" else connect_letters).summary(connection_id)
        failed_loads = loads.of_connection(str(connection_id))
    except RedisError:
        raise _no_redis()
    return Detail(connection_id=conn.connection_id, connection_name=conn.connection_name, writer=writer.name, can_list=writer.kind != "lake",
                  changes_total=changes["total"], changes_complete=changes["complete"], changes=changes["groups"],
                  loads=failed_loads)


@router.get("/{connection_id}/changes", response_model=List[OneChange])
def single_changes(connection_id: UUID, table_ref: Optional[str] = Query(None, max_length=255), reason: Optional[str] = Query(None, max_length=4000),
                   after: Optional[str] = Query(None, pattern=r"^\d{1,20}-\d{1,20}$", description="Go on after this id"),
                   limit: int = Query(100, ge=1, le=500), db: Session = Depends(get_db), user: User = Depends(can_read)):
    """Each message by itself, oldest first."""
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    if _writer(conn).kind == "lake":
        raise _no_single()
    try:
        return connect_letters.listed(connection_id, table_ref, reason, after, limit)
    except RedisError:
        raise _no_redis()


@router.post("/{connection_id}/changes/replay", response_model=Replayed, status_code=status.HTTP_202_ACCEPTED)
def replay_changes(connection_id: UUID, choice: ReplayChoice, db: Session = Depends(get_db),
                   user: User = Depends(can_change)):
    """The writer does the work. A message leaves the list once its rows are written, or when newer ones already are."""
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    writer = _writer(conn)
    if choice.id and writer.kind == "lake":
        raise _no_single()
    _note(db, conn, user, _about(choice, "replay", requested=True, force=choice.force))
    try:
        if writer.kind == "lake":
            return upkeep_dead_letters.replay(connection_id, choice.table_ref, choice.reason, choice.force)
        return connect_letters.replay(connection_id, writer.kind, choice.table_ref, choice.reason, choice.id, choice.force)
    except upkeep_dead_letters.CannotReplay as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, str(exc))
    except RedisError:
        raise _no_redis()


@router.post("/{connection_id}/changes/discard", response_model=Discarded)
def discard_changes(connection_id: UUID, choice: DiscardChoice, db: Session = Depends(get_db),
                    user: User = Depends(can_change)):
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    lake = _writer(conn).kind == "lake"
    if choice.id and lake:
        raise _no_single()
    _note(db, conn, user, _about(choice, "discard", requested=True, why=choice.why))
    try:
        if lake:
            result = upkeep_dead_letters.discard(connection_id, choice.table_ref, choice.reason)
        else:
            result = connect_letters.discard(connection_id, choice.table_ref, choice.reason, choice.id)
    except RedisError:
        raise _no_redis()
    _note(db, conn, user, _about(choice, "discard", **result))
    return result


@router.post("/{connection_id}/loads/{task_id}/retry", status_code=status.HTTP_204_NO_CONTENT)
def retry_load(connection_id: UUID, task_id: str, db: Session = Depends(get_db), user: User = Depends(can_change)):
    _get_connection_by_id(db, connection_id, user, include_relations=False)
    try:
        found = loads.retry(str(connection_id), task_id)
    except loads.CannotRetry as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, str(exc))
    except RedisError:
        raise _no_redis()
    if not found:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "This part is no longer in the list")


@router.delete("/{connection_id}/loads/{task_id}", status_code=status.HTTP_204_NO_CONTENT)
def discard_load(connection_id: UUID, task_id: str, db: Session = Depends(get_db), user: User = Depends(can_change)):
    conn = _get_connection_by_id(db, connection_id, user, include_relations=False)
    _note(db, conn, user, {"action": "discard_load", "task_id": task_id[:255]})
    try:
        found = loads.discard(str(connection_id), task_id)
    except RedisError:
        raise _no_redis()
    if not found:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "This part is no longer in the list")
