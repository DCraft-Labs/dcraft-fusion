"""Which lake tables a caller has, and where they are. Shared by the upkeep routes."""
from __future__ import annotations

from typing import Any, Dict

from fastapi import HTTPException, status
from sqlalchemy.orm import Session

from app.api.platform.deps import scoped
from app.auth.dependencies import CurrentUser
from app.models.platform import LakeTableStat, TableRule
from app.services.platform import upkeep_copies as copies, upkeep_destinations as destinations, upkeep_scheduler as scheduler


def every(db: Session, user: CurrentUser) -> Dict[str, Dict[str, Any]]:
    """Every table we know of: with a rule, filled by a connection, or measured before."""
    known = destinations.lake_tables(db, user.bank_id)
    out = {ref: {**place, "rule": None} for ref, place in known.items()}
    for rule in scoped(db.query(TableRule), TableRule, user):
        out[rule.table_ref] = {**destinations.place_of(rule, known, db), "rule": rule}
    for row in copies.of_bank(db, user.bank_id):
        if row.table_ref in out and row.taken_run:
            out.setdefault(row.table_ref + copies.HISTORY, {**out[row.table_ref], "lock_as": row.table_ref})
    for stat in scoped(db.query(LakeTableStat), LakeTableStat, user):
        out.setdefault(stat.table_ref, {"destination_id": stat.destination_id, "connection_id": None, "rule": None})
    return out


def find(db: Session, user: CurrentUser, table_ref: str) -> tuple[str, Dict[str, Any]]:
    ref = table_ref.lower()
    place = every(db, user).get(ref)
    if place is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Table not found")
    return ref, place


def lake(db: Session, user: CurrentUser, place: Dict[str, Any]) -> Dict[str, Any]:
    """The table's catalog, or why no job can run on it."""
    if place["destination_id"] is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="It is not known which destination holds this table")
    try:
        return scheduler.lake_of(destinations.find_destination(db, place["destination_id"]), user.bank_id)
    except destinations.Unsupported as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc))
