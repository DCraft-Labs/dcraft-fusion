"""Shared pieces of the privacy module: the person hash, legal holds and module options.

The person's value is personal data. Only ``person_encrypted`` may hold it, and only until
the request closes. Everything else uses the keyed hash.
"""
from __future__ import annotations

import hashlib
import hmac
import os
from datetime import datetime, timezone
from typing import Any, Dict, Iterable, List, Optional
from uuid import UUID

from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.config import settings
from app.models.platform import LegalHold, ModuleSetting
from app.services.platform import privacy_spelling
from app.services.platform.privacy_spelling import normalize

MIN_KEY_LENGTH = 32


class KeyMissing(Exception):
    """PERSON_HASH_KEY is not set, or too short to protect the hashes."""

    def __init__(self) -> None:
        super().__init__(f"PERSON_HASH_KEY must be set to at least {MIN_KEY_LENGTH} characters")


def hash_key() -> bytes:
    key = getattr(settings, "PERSON_HASH_KEY", "") or os.getenv("PERSON_HASH_KEY", "")
    if len(key.encode("utf-8")) < MIN_KEY_LENGTH:
        raise KeyMissing()
    return key.encode("utf-8")


def person_hash(value: str) -> str:
    """HMAC-SHA256 (hex) of ``normalize(value)``, as contract/README.md section 3 defines it."""
    return hash_of(normalize(value))


def hash_of(spelling: str) -> str:
    return hmac.new(hash_key(), spelling.encode("utf-8"), hashlib.sha256).hexdigest()


def is_person(value: str, wanted: str) -> bool:
    """Whether this value, from a column of text, is the person with this hash."""
    return any(hmac.compare_digest(hash_of(s), wanted) for s in privacy_spelling.of_text(value))


def mentions(text: Optional[str], person: str) -> bool:
    """Whether free text repeats the person. Very short values would match by accident."""
    where = privacy_spelling.plain(text or "")
    return any(len(needle) >= 4 and needle in where for needle in {*privacy_spelling.written(normalize(person)), privacy_spelling.plain(person)})


def names_hash(text: str, wanted: str) -> bool:
    """Whether one word of the text, or all of it, is the person of whom only the hash is known."""
    return any(is_person(w, wanted) for w in {text, *text.split(), *(w.strip(".,;:!?()[]<>\"'") for w in text.split())})


def now() -> datetime:
    return datetime.now(timezone.utc)


def owned(query, model, bank_id: Optional[UUID]):
    return query.filter(model.bank_id.is_(None) if bank_id is None else model.bank_id == bank_id)


def options(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    """``erasure_deadline_days`` (30) and ``erase_may_remove_refs`` (false: a branch or tag
    that still holds the person stops the erasure instead of being removed)."""
    row = owned(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "privacy").first()
    found = (row.options if row else None) or {}
    try:
        days = min(max(int(found.get("erasure_deadline_days", 30)), 1), 730)
    except (TypeError, ValueError):
        days = 30
    return {"erasure_deadline_days": days, "erase_may_remove_refs": found.get("erase_may_remove_refs") is True}


def active_holds(db: Session, bank_id: Optional[UUID], person: str, table_refs: Iterable[str]) -> List[LegalHold]:
    """Holds that forbid erasing this person (given as hash) from any of these tables."""
    at = now()
    return (owned(db.query(LegalHold), LegalHold, bank_id)
            .filter(LegalHold.released_at.is_(None), LegalHold.starts_at <= at,
                    or_(LegalHold.ends_at.is_(None), LegalHold.ends_at > at),
                    or_(LegalHold.person_hash.is_(None), LegalHold.person_hash == person),
                    or_(LegalHold.table_ref.is_(None), LegalHold.table_ref.in_(list(table_refs))))
            .order_by(LegalHold.starts_at).all())
