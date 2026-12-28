"""The person who answers for a table. Alerts, contracts and the rules on waste name this person."""
from __future__ import annotations

from typing import Any, Dict, Iterable, Optional
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session
from sqlalchemy import text

from app.models.auth import User
from app.models.lineage import TableOwner
from app.models.platform import NO_BANK
from app.services.platform import evidence
from app.services.platform.access_tables import mine


class Refused(Exception):
    """Why this person cannot answer for a table, for the one who asked."""


def of_many(db: Session, bank_id: Optional[UUID], refs: Optional[Iterable[str]] = None) -> Dict[str, Dict[str, Any]]:
    """``{table_ref: {user_id, name, active}}``. Without ``refs``: every table that has somebody."""
    query = mine(db.query(TableOwner, User), TableOwner, bank_id).outerjoin(User, User.user_id == TableOwner.user_id)
    if refs is not None:
        query = query.filter(TableOwner.table_ref.in_([r.lower() for r in refs]))
    return {o.table_ref: {"user_id": o.user_id, "name": _name(u), "active": bool(u and u.is_active)} for o, u in query}


def of(db: Session, bank_id: Optional[UUID], table_ref: str) -> Optional[Dict[str, Any]]:
    return of_many(db, bank_id, [table_ref]).get(table_ref.lower())


def sentence(owner: Optional[Dict[str, Any]]) -> str:
    """For the end of an alert."""
    if owner is None:
        return " Nobody is named as responsible for this table."
    return f" Responsible: {owner['name']}{'' if owner['active'] else ', who has no active account any more'}."


def _name(user: Optional[User]) -> str:
    if user is None:
        return "a person who was removed"
    return user.full_name or " ".join(n for n in (user.first_name, user.last_name) if n) or user.username


def candidates(db: Session, bank_id: Optional[UUID]) -> list:
    query = db.query(User).filter(User.is_active.is_(True))
    query = query.filter(User.bank_id == bank_id) if bank_id is not None else query.filter(User.bank_id.is_(None))
    return [{"user_id": u.user_id, "name": _name(u)} for u in query.order_by(User.username).limit(500)]


def put(db: Session, bank_id: Optional[UUID], table_ref: str, user_id: Optional[UUID], by: UUID) -> None:
    """``None`` takes the person off the table. The caller commits."""
    ref = table_ref.strip().lower()
    if user_id is None:
        mine(db.query(TableOwner), TableOwner, bank_id).filter(TableOwner.table_ref == ref).delete(synchronize_session=False)
    else:
        user = db.get(User, user_id)
        if user is None or not user.is_active or user.bank_id != bank_id:
            raise Refused("Choose a person of your organization with an active account.")
        db.execute(pg_insert(TableOwner).values(table_ref=ref, user_id=user_id, bank_id=bank_id, created_by=by).on_conflict_do_update(
            index_elements=[text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "table_ref"], set_={"user_id": user_id, "updated_at": text("now()")}))
    evidence.append(db, bank_id=bank_id, actor=f"user:{by}", kind="table_owner", subject=ref,
                    body={"user_id": str(user_id) if user_id else None})
