"""Which lake tables hold the rows of another table: the history of a table and its newest changes (``upkeep_history``)."""
from __future__ import annotations

from typing import Any, Callable, Dict, Iterator, List, Optional, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app.services.platform.upkeep_models import LakeTableHistory

HISTORY, CHANGES = "_history", "_changes"


def of_bank(db: Session, bank_id: Optional[UUID]) -> List[LakeTableHistory]:
    return (db.query(LakeTableHistory)
            .filter(LakeTableHistory.bank_id.is_(None) if bank_id is None else LakeTableHistory.bank_id == bank_id)
            .order_by(LakeTableHistory.table_ref).all())


def copies(db: Session, bank_id: Optional[UUID]) -> Iterator[Tuple[str, str]]:
    """``(table, copy)`` for every table that holds rows of another one. A copy has the same columns, with the same tags."""
    for row in of_bank(db, bank_id):
        for suffix in (CHANGES, HISTORY):
            yield row.table_ref, row.table_ref + suffix


def inherit(db: Session, bank_id: Optional[UUID], tables: Dict[str, Any], take: Callable[[Any, Any], None],
            new: Callable[[], Any]) -> None:
    """What is known of a table also holds for its copies: ``take(copy's entry, table's entry)``."""
    for ref, copy in copies(db, bank_id):
        if ref in tables:
            take(tables.setdefault(copy, new()), tables[ref])
