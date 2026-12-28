"""People whom Okta or Entra told us about (``directory_people``) and who were erased.

The table holds mail addresses, so an erasure removes the person there as well, and later readings of
the directory leave them out. Whoever is missing there is in no group, so rules by group give them nothing.
A person is recognised by the mail address or by their id in the directory, not by a customer number.
"""
from __future__ import annotations

from typing import Any, Dict, List, Optional, Sequence, Set, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.directory import Directory, DirectoryPerson
from app.models.platform import SuppressedPerson
from app.models.source_destination import Source
from app.services.platform import privacy, privacy_spelling


def _erased(db: Session, bank_id: Optional[UUID]) -> Set[str]:
    return {h for (h,) in privacy.owned(db.query(SuppressedPerson.person_hash), SuppressedPerson, bank_id)
            .filter(SuppressedPerson.released_at.is_(None)).distinct()}


def forget(db: Session, bank_id: Optional[UUID], person_hash: str) -> int:
    """Remove one person from every directory of a customer. Joins the caller's transaction, which has
    written the do-not-load list: a reading that waits for our lock sees the list afterwards."""
    removed = 0
    mine = privacy.owned(db.query(Source.source_id), Source, bank_id)
    for directory in db.query(Directory).filter(Directory.source_id.in_(mine)).order_by(Directory.source_id).with_for_update():
        rows = db.query(DirectoryPerson).filter(DirectoryPerson.source_id == directory.source_id)
        ids = [i for i, email in rows.with_entities(DirectoryPerson.person_id, DirectoryPerson.email)
               if privacy.is_person(email, person_hash) or privacy.is_person(i, person_hash)]
        if ids:
            removed += rows.filter(DirectoryPerson.person_id.in_(ids)).delete(synchronize_session=False)
            directory.version = Directory.version + 1
    return removed


def keep_out(db: Session, source_id: UUID, people: Sequence[Dict[str, Any]]) -> Tuple[List[Dict[str, Any]], List[str]]:
    """Of the people a directory names: those who may be stored, and the ids of those who were erased."""
    source = db.get(Source, source_id)
    erased = _erased(db, source.bank_id) if source is not None and people else set()
    if not erased:
        return list(people), []
    out = [p["id"] for p in people if erased & {privacy.hash_of(s) for v in (p["email"], p["id"]) for s in privacy_spelling.of_text(v)}]
    return [p for p in people if p["id"] not in set(out)], out
