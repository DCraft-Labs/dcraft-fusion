"""How fresh and how complete the copy of each table is, and the limits a person sets for it."""
from datetime import datetime, timezone
from typing import Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api import table_links, table_values
from app.api.connections import _get_connection_by_id
from app.auth.dependencies import get_current_user, require_permission
from app.config import settings
from app.database import get_db
from app.models.auth import User
from app.models.connection import Stream
from app.models.table_watch import TableCheck, TableLimit
from app.services.table_watch import judge, rounds, values_round

router = APIRouter()
router.include_router(table_values.router)
router.include_router(table_links.router)


class LimitsIn(BaseModel):
    """Null: the limit of the connection, and without one the usual limit."""

    is_watched: Optional[bool] = None
    time_column: Optional[str] = Field(None, max_length=255)
    behind_minutes: Optional[int] = Field(None, ge=1, le=7 * 1440)
    drop_percent: Optional[int] = Field(None, ge=1, le=100)
    empty_points: Optional[int] = Field(None, ge=1, le=100)
    check_values: Optional[bool] = Field(None, description="Look for values that seem wrong. Off while nobody switched it on")
    check_links: Optional[bool] = Field(None, description="Look for rows that point at nothing. Off while nobody switched it on")


class LimitsPut(LimitsIn):
    source_table: str = Field("", max_length=512, description="schema.table; empty: all tables of the connection")


class Emptier(BaseModel):
    column: str
    before: float
    now: float


class TableState(BaseModel):
    source_table: str
    copy_table: Optional[str] = None
    is_watched: bool
    set: LimitsIn = Field(description="What a person set for this table")
    behind_minutes: int
    drop_percent: int
    empty_points: int
    time_column: Optional[str] = Field(None, description="The column that was used")
    source_newest: Optional[datetime] = None
    copy_newest: Optional[datetime] = None
    behind_since: Optional[datetime] = None
    is_behind: bool = False
    fresh_problem: Optional[str] = None
    row_count: Optional[int] = None
    rows_before: Optional[int] = None
    lost_rows: bool = False
    emptier: List[Emptier] = []
    content_problem: Optional[str] = None
    check_values: bool = False
    findings: List[table_values.Finding] = []
    values_at: Optional[datetime] = None
    values_problem: Optional[str] = None
    check_links: bool = False
    links: List[table_links.LinkState] = []
    checked_at: Optional[datetime] = None


class TableChecksOut(BaseModel):
    state: str = Field(description="on, off (switched off on this server), paused or loading")
    all_tables: LimitsIn = Field(description="What a person set for the whole connection")
    usual: Dict[str, int]
    tables: List[TableState]


def _set(row: Optional[TableLimit]) -> LimitsIn:
    return LimitsIn(**{f: getattr(row, f) for f in LimitsIn.model_fields}) if row else LimitsIn()


@router.get("/{connection_id}/table-checks", response_model=TableChecksOut)
def get_table_checks(connection_id: UUID, db: Session = Depends(get_db), user: User = Depends(get_current_user)):
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    state = ("off" if not settings.TABLE_CHECKS else "paused" if conn.status != "active" else
             "loading" if rounds.is_loading(db, conn) else "on")
    limits, now = rounds.limits_of(db, connection_id), datetime.now(timezone.utc)
    checks = {c.source_table: c for c in db.query(TableCheck).filter(TableCheck.connection_id == connection_id)}
    links = table_links.of(db, connection_id)
    out = []
    for stream in db.query(Stream).filter(Stream.connection_id == connection_id, Stream.is_enabled.is_(True)):
        name = rounds.name_of(stream)
        check, own, valid = checks.get(name), limits.get(name), rounds.merge(limits.get(""), limits.get(name))
        table = TableState(source_table=name, set=_set(own), links=links.get(name, []), **{f: getattr(valid, f) for f in rounds.FIELDS})
        if check is not None and valid.is_watched:
            table = table.model_copy(update={
                **{f: getattr(check, f) for f in ("copy_table", "time_column", "source_newest", "copy_newest", "behind_since",
                                                  "fresh_problem", "row_count", "rows_before", "content_problem", "values_at", "values_problem")},
                "findings": values_round.shown(check.value_findings, own),
                "is_behind": judge.is_behind(check.behind_since, valid.behind_minutes, now),
                "lost_rows": judge.lost_rows(check.rows_before, check.row_count, valid.drop_percent),
                "emptier": [Emptier(column=c, before=e["before"], now=e["now"]) for c, e in sorted(check.emptier.items())],
                "checked_at": check.updated_at})
        out.append(table)
    out.sort(key=lambda t: (not (t.is_behind or t.lost_rows or t.emptier), t.fresh_problem is None, t.source_table))
    return TableChecksOut(state=state, all_tables=_set(limits.get("")), tables=out, usual={
        "behind_minutes": judge.BEHIND_MINUTES, "drop_percent": judge.DROP_PERCENT, "empty_points": judge.EMPTY_POINTS})


@router.put("/{connection_id}/table-checks/limits", status_code=status.HTTP_204_NO_CONTENT,
            dependencies=[Depends(require_permission("connections:update"))])
def set_table_limits(connection_id: UUID, body: LimitsPut, db: Session = Depends(get_db), user: User = Depends(get_current_user)):
    """Replaces what was set for this table. The next check, within a minute or two, uses it."""
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    if body.source_table:
        if body.source_table not in {rounds.name_of(s) for s in db.query(Stream).filter(Stream.connection_id == connection_id)}:
            raise HTTPException(status.HTTP_404_NOT_FOUND, "This connection has no such table")
    elif body.time_column:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, "A time column is chosen for one table")
    values = {f: getattr(body, f) for f in LimitsIn.model_fields}
    values["time_column"] = (body.time_column or "").strip() or None
    row = rounds.limits_of(db, connection_id).get(body.source_table)
    if row is None:
        row = TableLimit(connection_id=connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id, source_table=body.source_table)
        db.add(row)
    for name, value in values.items():
        setattr(row, name, value)
    row.updated_by = user.user_id
    due = db.query(TableCheck).filter(TableCheck.connection_id == connection_id)
    if body.source_table:
        due = due.filter(TableCheck.source_table == body.source_table)
    for check in due:
        check.values_at = check.links_at = None  # switched on just now: look at the next round
        check.updated_at = datetime.now(timezone.utc) - rounds.EVERY
    db.commit()
