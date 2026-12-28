"""Links between the tables of a connection: what was found, and what a person says about them."""
from datetime import datetime, timezone
from typing import Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.connections import _get_connection_by_id
from app.auth.dependencies import require_permission
from app.database import get_db
from app.models.auth import User
from app.models.connection import Stream
from app.models.table_watch import TableCheck, TableLink
from app.services.table_watch import links, links_round, rounds

router = APIRouter()


class LinkState(BaseModel):
    table_link_id: UUID
    child_columns: List[str]
    parent_table: str
    parent_columns: List[str]
    origin: str = Field(description="source (a foreign key), name (a guess) or person")
    state: str = Field(description="proposed: looked at but raises no alert; checked; refused")
    wait_minutes: int
    orphan_rows: Optional[int] = Field(None, description="Rows that have pointed at nothing for longer than a row may wait")
    on_the_way: int = Field(0, description="Missing values whose row may still arrive")
    rows_looked_at: Optional[int] = None
    examples: List[str] = []
    problem: Optional[str] = None
    checked_at: Optional[datetime] = None


class LinkIn(BaseModel):
    child_table: str = Field(max_length=512)
    child_columns: List[str] = Field(min_length=1, max_length=8)
    parent_table: str = Field(max_length=512)
    parent_columns: List[str] = Field(min_length=1, max_length=8)


class LinkSet(BaseModel):
    state: Literal["checked", "refused"]
    wait_minutes: Optional[int] = Field(None, ge=0, le=7 * 1440)


def of(db: Session, connection_id: UUID) -> Dict[str, List[LinkState]]:
    out: Dict[str, List[LinkState]] = {}
    for row in db.query(TableLink).filter(TableLink.connection_id == connection_id).order_by(TableLink.parent_table, TableLink.created_at):
        waiting = len(row.waiting or {})
        out.setdefault(row.child_table, []).append(LinkState(
            **{f: getattr(row, f) for f in ("table_link_id", "child_columns", "parent_table", "parent_columns", "origin", "state",
                                            "orphan_rows", "rows_looked_at", "examples", "problem", "checked_at")},
            wait_minutes=links.WAIT_MINUTES if row.wait_minutes is None else row.wait_minutes,
            on_the_way=0 if row.orphan_rows else waiting))
    return out


def _again(db: Session, connection_id: UUID, child: str) -> None:
    """Look at the next round."""
    for check in db.query(TableCheck).filter_by(connection_id=connection_id, source_table=child):
        check.updated_at = datetime.now(timezone.utc) - rounds.EVERY


@router.post("/{connection_id}/table-checks/links", status_code=status.HTTP_204_NO_CONTENT, summary="Say which table a column points at")
def add_link(connection_id: UUID, body: LinkIn, db: Session = Depends(get_db), user: User = Depends(require_permission("connections:update"))):
    """Say which table columns of a table point at."""
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    tables = {rounds.name_of(s) for s in db.query(Stream).filter(Stream.connection_id == connection_id)}
    if body.child_table not in tables or body.parent_table not in tables:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "This connection has no such table")
    if len(body.child_columns) != len(body.parent_columns) or not all(c.strip() for c in body.child_columns + body.parent_columns):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, "Name as many columns on the one side as on the other")
    link = links.Link(body.child_table, [c.strip() for c in body.child_columns], body.parent_table, [c.strip() for c in body.parent_columns])
    if links_round.add(db, conn, link, "person", "checked") is None:
        for row in db.query(TableLink).filter_by(connection_id=connection_id, child_table=link.child, parent_table=link.parent):
            if (row.child_columns, row.parent_columns) == (link.child_columns, link.parent_columns):
                row.state, row.checked_at = "checked", None
    _again(db, connection_id, body.child_table)
    db.commit()


@router.put("/{connection_id}/table-checks/links/{link_id}", status_code=status.HTTP_204_NO_CONTENT)
def set_link(connection_id: UUID, link_id: UUID, body: LinkSet, db: Session = Depends(get_db),
             user: User = Depends(require_permission("connections:update"))):
    """"checked": this is a link, tell me when rows break it. "refused": it is none, stop looking."""
    _get_connection_by_id(db, connection_id, user, include_streams=False)
    row = db.query(TableLink).filter_by(connection_id=connection_id, table_link_id=link_id).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "There is no such link")
    row.state, row.checked_at = body.state, None
    if body.wait_minutes is not None:
        row.wait_minutes = body.wait_minutes
    if body.state == "refused":
        row.orphan_rows, row.waiting, row.examples, row.problem = None, {}, [], None
    _again(db, connection_id, row.child_table)
    db.commit()
