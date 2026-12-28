"""One key per person. The values of a person are stored encrypted with it (``sealed.py``); when it is destroyed, every
copy and backup of these values can no longer be read.

A key is stored only sealed with the customer's data key. The writers ask for the keys of a whole batch at once.
"""
from __future__ import annotations

import os
import uuid
from typing import Dict, Iterable, List, NamedTuple, Optional
from uuid import UUID

from cryptography.exceptions import InvalidTag
from sqlalchemy import text
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.services.keys import store
from app.services.keys.models import PersonKey
from app.services.keys.sealed import box, unbox

HASH, TOKENS = "hash", "tokens"  # fixed keys of the customer, kept like those of people
VALID_FOR = 600  # seconds that a writer may keep a key
MOST = 5000


class Opened(NamedTuple):
    key_id: UUID
    key: bytes


def _about(key_id: UUID) -> bytes:
    return b"dcraft person key 1 " + key_id.bytes


def _mine(query, bank_id: Optional[UUID]):
    return query.filter(PersonKey.bank_id.is_(None) if bank_id is None else PersonKey.bank_id == bank_id)


def _open(row) -> bytes:
    try:
        return unbox(store.data_key(row.data_key_id), _about(row.key_id), bytes(row.sealed))
    except InvalidTag:
        raise store.KeyUnavailable("The key of a person cannot be opened: it was damaged or belongs to another data key") from None


def keys_for(db: Session, bank_id: Optional[UUID], names: List[str]) -> Dict[str, Opened]:
    """The key of each person hash. Those without one get one. Joins the caller's transaction."""
    wanted = list(dict.fromkeys(names))
    with store.using(db):
        found = {r.person_hash: r for r in _read(db, bank_id, wanted)}
        missing = [n for n in wanted if n not in found]
        if missing:
            data = store.active(db, bank_id)
            if data is None:
                # Two writers may start at once: only one data key becomes the active one.
                db.execute(text("SELECT pg_advisory_xact_lock(hashtext(:what))"), {"what": f"customer data key {bank_id}"})
                data = store.active(db, bank_id) or store.new_key(db, bank_id, None)
            opened = store.data_key(data.data_key_id)
            rows = []
            for name in sorted(missing):  # one order for all, so that two writers cannot block each other
                ident = uuid.uuid4()
                rows.append({"key_id": ident, "bank_id": bank_id, "person_hash": name, "data_key_id": data.data_key_id,
                             "sealed": box(opened, _about(ident), os.urandom(32))})
            db.execute(insert(PersonKey).on_conflict_do_nothing(), rows)
            found.update((r.person_hash, r) for r in _read(db, bank_id, missing))  # another writer may have been first
        return {name: Opened(found[name].key_id, _open(found[name])) for name in wanted}


def _read(db: Session, bank_id: Optional[UUID], names: List[str]) -> Iterable:
    return _mine(db.query(PersonKey.person_hash, PersonKey.key_id, PersonKey.data_key_id, PersonKey.sealed), bank_id).filter(
        PersonKey.person_hash.in_(names), PersonKey.destroyed_at.is_(None))


def open_keys(db: Session, bank_id: Optional[UUID], idents: List[UUID]) -> Dict[UUID, bytes]:
    """The keys with these IDs, for a reader. Destroyed ones and those of other customers are left out."""
    with store.using(db):
        rows = _mine(db.query(PersonKey.key_id, PersonKey.data_key_id, PersonKey.sealed), bank_id).filter(
            PersonKey.key_id.in_(idents), PersonKey.sealed.isnot(None), PersonKey.person_hash.notin_((HASH, TOKENS)))
        return {r.key_id: _open(r) for r in rows}


def fixed_key(db: Session, bank_id: Optional[UUID], name: str) -> bytes:
    return keys_for(db, bank_id, [name])[name].key


def destroy(db: Session, bank_id: Optional[UUID], person_hashes: Iterable[str], request_id: Optional[UUID]) -> int:
    """Destroy the keys of a person. This cannot be undone. Returns how many there were. Joins the caller's transaction."""
    names = [h for h in person_hashes if len(h) == 64]
    return _mine(db.query(PersonKey), bank_id).filter(PersonKey.person_hash.in_(names), PersonKey.destroyed_at.is_(None)).update(
        {"sealed": None, "destroyed_at": text("now()"), "erasure_request_id": request_id}, synchronize_session=False)


def counts(db: Session, bank_id: Optional[UUID]) -> Dict[str, int]:
    from sqlalchemy import func
    alive, gone = _mine(db.query(func.count().filter(PersonKey.destroyed_at.is_(None)), func.count(PersonKey.destroyed_at)), bank_id).filter(
        PersonKey.person_hash.notin_((HASH, TOKENS, "0" * 64))).one()
    return {"people": alive, "destroyed": gone}


def move_some(db: Session, bank_id: Optional[UUID], to: UUID, most: int = 2000) -> int:
    """Seal keys again with another data key. Returns how many. Joins the caller's transaction."""
    with store.using(db):
        rows = _mine(db.query(PersonKey), bank_id).filter(PersonKey.data_key_id != to, PersonKey.sealed.isnot(None)).limit(most).with_for_update(
            skip_locked=True).all()
        fresh = store.data_key(to)
        values = [{"key_id": r.key_id, "data_key_id": to, "sealed": box(fresh, _about(r.key_id), _open(r))} for r in rows]
    if values:
        db.bulk_update_mappings(PersonKey, values)
        db.flush()
        for r in rows:
            db.expunge(r)
    return len(values)
