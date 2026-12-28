"""Capture, for people: which columns a connection copies, and loading single tables again."""
from __future__ import annotations

from types import SimpleNamespace
from typing import Dict, List, Optional, Union
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import BaseModel, Field, StrictInt, StrictStr
from sqlalchemy.orm import Session

from app import connectors
from app.auth.dependencies import CurrentUser, require_permission
from app.auth.scope import in_reach
from app.database import get_db
from app.models.connection import Connection
from app.models.source_destination import Destination, Source
from app.services.audit_log import record_audit
from app.services.platform import capture_columns, capture_loads, capture_modes, capture_tables, residency_gate

router = APIRouter()
Key = Optional[Union[StrictInt, StrictStr]]


class Possible(BaseModel):
    possible: bool
    reason: str = ""


class ColumnsOut(BaseModel):
    stream_id: UUID
    columns: Optional[List[str]]  # names at the source; empty: all, also ones added later
    renames: dict
    emptied: List[str]  # names at the destination that were filled earlier and are null now
    never_applied: bool  # chosen in an older version, which copied every column all the same


class ReloadIn(BaseModel):
    stream_ids: List[UUID] = Field(min_length=1, max_length=1000)
    key_from: Key = None
    key_to: Key = None


class ReloadOut(BaseModel):
    tag: str
    tables: int
    message: str


def connection_of(db: Session, connection_id: UUID, user: CurrentUser) -> Connection:
    from app.api.connections import _get_connection_by_id  # it imports the services, so not at the top

    return _get_connection_by_id(db, connection_id, user)


def _in_reach(db: Session, model, column, row_id: UUID, user: CurrentUser):
    row = db.query(model).filter(column == row_id, in_reach(model, user), model.is_deleted.is_(False)).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


@router.get("/columns/possible", response_model=Possible, summary="Can columns be left out between these two")
def possible(source_id: UUID, destination_id: UUID, db: Session = Depends(get_db),
             user: CurrentUser = Depends(require_permission("connections:read"))) -> Possible:
    reason = capture_columns.why_not(_in_reach(db, Source, Source.source_id, source_id, user),
                                     _in_reach(db, Destination, Destination.destination_id, destination_id, user))
    return Possible(possible=reason is None, reason=reason or "")


class LeftOut(BaseModel):
    connection_id: UUID
    connection_name: str
    columns: List[str]  # at the source; they never leave the capture worker
    emptied: List[str]  # at the destination; filled earlier, null now


@router.get("/columns/left-out", response_model=List[LeftOut], summary="Columns that are missing in a table on purpose")
def left_out(table_ref: str = Query(min_length=1, max_length=600), db: Session = Depends(get_db),
             user: CurrentUser = Depends(require_permission("connections:read"))) -> List[LeftOut]:
    return [LeftOut(**found) for found in capture_columns.left_out(db, table_ref, user.bank_id)]


class ModesPossible(BaseModel):
    not_possible: Dict[str, str]  # way of copying -> why not


@router.get("/modes/possible", response_model=ModesPossible, summary="Ways of copying that do not work between these two")
def modes_possible(source_id: UUID, destination_id: UUID, db: Session = Depends(get_db),
                   user: CurrentUser = Depends(require_permission("connections:read"))) -> ModesPossible:
    pair = SimpleNamespace(source=_in_reach(db, Source, Source.source_id, source_id, user),
                           destination=_in_reach(db, Destination, Destination.destination_id, destination_id, user))
    reasons = {m: capture_modes.why_not(pair, m) for m in (capture_modes.FOLLOW, capture_modes.ONCE, capture_modes.CHANGES)}
    return ModesPossible(not_possible={m: why for m, why in reasons.items() if why})


@router.get("/connections/{connection_id}/columns", response_model=List[ColumnsOut])
def list_columns(connection_id: UUID, db: Session = Depends(get_db),
                 user: CurrentUser = Depends(require_permission("connections:read"))) -> List[ColumnsOut]:
    """Tables with a choice of columns. Tables that copy every column are not listed."""
    streams = connection_of(db, connection_id, user).streams
    rows, out = capture_columns.applied(db, [s.stream_id for s in streams]), []
    for stream in streams:
        row = rows.get(stream.stream_id)
        if row is not None:
            out.append(ColumnsOut(stream_id=stream.stream_id, columns=row.columns, renames=row.renames,
                                  emptied=[c["name"] for c in row.emptied], never_applied=False))
        elif stream.selected_columns or stream.column_mapping:
            out.append(ColumnsOut(stream_id=stream.stream_id, columns=stream.selected_columns, renames=stream.column_mapping or {},
                                  emptied=[], never_applied=True))
    return out


def may_reload(db: Session, connection: Connection) -> None:
    residency_gate.require(db, connection)
    if not capture_loads.loaded_by_capture(connection):
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Single tables cannot be loaded again on this connection. Use 'Load again' for all of them.")
    if capture_modes.mode_of(db, connection) == capture_modes.CHANGES:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=capture_modes.NOTHING_LOADED)
    if connection.status == capture_modes.COMPLETED:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This connection copies once and is completed. Start its next copy instead.")
    if connection.status != "active":
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Resume the connection first. Its tables are then loaded again without a reload.")


@router.post("/connections/{connection_id}/reload", response_model=ReloadOut, status_code=status.HTTP_202_ACCEPTED)
def reload_tables(connection_id: UUID, body: ReloadIn, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(require_permission("connections:update"))) -> ReloadOut:
    """Loads some tables again, or the rows of one table with their key in a range. Everything else goes on."""
    connection = connection_of(db, connection_id, user)
    may_reload(db, connection)
    wanted = set(body.stream_ids)
    streams = [s for s in connection.streams if s.stream_id in wanted and s.is_enabled]
    if len(streams) != len(wanted):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Some of these tables are not copied by this connection")
    keys = capture_tables.KeyRange(body.key_from, body.key_to)
    if keys != capture_tables.WHOLE:
        _check_range(connection, streams, keys)
    tag = capture_tables.request(db, connection, streams, user.user_id, keys)
    record_audit(db, "connection.reload_tables", user=user, resource_type="connection", resource_id=str(connection_id),
                 details={"reload": tag, "tables": [f"{s.source_schema_name or ''}.{s.source_table_name}" for s in streams],
                          "part": keys != capture_tables.WHOLE})
    db.commit()
    message = "The capture worker starts within a minute. Changes keep arriving meanwhile."
    if keys != capture_tables.WHOLE:
        message += " Rows in this range that were deleted at the source stay in the copy; only a full reload removes them."
    return ReloadOut(tag=tag, tables=len(streams), message=message)


def _check_range(connection: Connection, streams: list, keys: capture_tables.KeyRange) -> None:
    def refuse(text: str):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=text)

    kind = connection.source.connector_definition.connector_type
    if connectors.find("source", kind):
        refuse(f"Sources of the type {kind} can only load whole tables again.")
    if len(streams) != 1:
        refuse("Choose one table to load a range of keys.")
    if keys.first is not None and keys.last is not None:
        if type(keys.first) is not type(keys.last):
            refuse("Both ends of the range must be of the same kind.")
        if isinstance(keys.first, int) and keys.first > keys.last:
            refuse("The range is empty: its first key comes after its last one.")
