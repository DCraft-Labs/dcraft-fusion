"""How a copy that is not Iceberg is doing: reloads, shared tables, and destinations of the older PostgreSQL writer."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Optional
from uuid import UUID

import redis
from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform.deps import worker_token
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.auth.scope import in_reach, may_open
from app.database import get_db
from app.models.connection import Connection
from app.models.source_destination import Destination
from app.services.audit_log import record_audit
from app.services.platform import connect_tables, old_writer

router = APIRouter()
internal = APIRouter(dependencies=[Depends(worker_token)])


class ReloadedTable(BaseModel):
    table_ref: str = Field(max_length=512)
    removed: int = Field(ge=0)
    kept_because: str = Field("", max_length=4000)


class ReloadedIn(BaseModel):
    tables: List[ReloadedTable]


class ReloadOut(ReloadedTable):
    ended_at: datetime


class SharedOut(BaseModel):
    table_ref: str
    with_: List[str] = Field(serialization_alias="with")


class CopyOut(BaseModel):
    reloads: List[ReloadOut]
    shared: List[SharedOut]
    needs_move: Optional[UUID] = Field(None, description="The destination that must be moved to the present writer first")


class WriterOut(BaseModel):
    needs_move: bool
    moved_at: Optional[datetime] = None
    connections: List[str] = []


class MovedOut(BaseModel):
    loading_again: List[str]
    message: str


def _connection(db: Session, connection_id: UUID) -> Connection:
    found = db.query(Connection).filter(Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).first()
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    return found


@router.get("/connections/{connection_id}/copy", response_model=CopyOut, summary="What the last reloads removed, and tables that something else fills too")
def copy_state(connection_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> CopyOut:
    conn = _connection(db, connection_id)
    if not may_open(conn, user):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    return CopyOut(
        reloads=[ReloadOut.model_validate(r, from_attributes=True) for r in connect_tables.last_reloads(db, connection_id)],
        shared=[SharedOut(table_ref=s["table_ref"], with_=s["with"]) for s in connect_tables.shared_with(db, conn, user)],
        needs_move=conn.destination_id if old_writer.is_old(conn.destination) else None)


def _destination(db: Session, destination_id: UUID, user: CurrentUser) -> Destination:
    found = db.query(Destination).filter(
        Destination.destination_id == destination_id, in_reach(Destination, user), Destination.is_deleted.is_(False)).first()
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Destination not found")
    return found


@router.get("/destinations/{destination_id}/writer", response_model=WriterOut, summary="Whether a PostgreSQL destination still needs to be moved")
def writer_of(destination_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> WriterOut:
    dest = _destination(db, destination_id, user)
    return WriterOut(needs_move=old_writer.is_old(dest), moved_at=(dest.connection_config or {}).get("moved_at"),
                     connections=[c.connection_name for c in old_writer.connections_of(db, dest) if c.sub_tenant_id == dest.sub_tenant_id])


@router.post("/destinations/{destination_id}/move", response_model=MovedOut, summary="Hand a PostgreSQL destination to the present writer")
def move_destination(destination_id: UUID, db: Session = Depends(get_db),
                     user: CurrentUser = Depends(require_permission("destinations:update"))) -> MovedOut:
    """Its tables are loaded again. Rows that are gone at the source are then removed, also rows that another program wrote."""
    dest = _destination(db, destination_id, user)
    try:
        active = old_writer.move(db, dest)
    except old_writer.CannotMove as exc:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc)) from exc
    except redis.RedisError as exc:
        db.rollback()
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="Redis does not answer, so nothing was changed. Try again") from exc
    names = [c.connection_name for c in active]
    record_audit(db, "destination.move_writer", user=user, resource_type="destination", resource_id=str(destination_id), details={"connections": len(names)})
    db.commit()
    return MovedOut(loading_again=names, message="The tables are loaded again. This starts within about five minutes." if names else
                    "Moved. Its tables are loaded when a connection is resumed or added.")


# ---------------------------------------------------------------- for the writers
@internal.get("/connections/{connection_id}/tables", summary="The tables of a connection, and which of them something else fills too")
def tables_to_write(connection_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    return {"tables": connect_tables.tables(db, _connection(db, connection_id))}


@internal.post("/connections/{connection_id}/reloaded", status_code=status.HTTP_204_NO_CONTENT, summary="A reload has ended")
def reloaded(connection_id: UUID, payload: ReloadedIn, db: Session = Depends(get_db)) -> Response:
    connect_tables.save_reloads(db, _connection(db, connection_id), [t.model_dump() for t in payload.tables])
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
