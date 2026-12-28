"""What people typed into the search, and who asked: an erased person can stand in it."""
from __future__ import annotations

from typing import Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.search import SearchQuery, SearchQuestion
from app.services.platform.privacy import mentions, owned

AT_ONCE = 1000


def forget(db: Session, bank_id: Optional[UUID], person: str) -> int:
    """Delete the entries that hold the person's value. Joins the caller's transaction."""
    removed = 0
    for model, key, texts in ((SearchQuery, SearchQuery.search_query_id, (SearchQuery.question, SearchQuery.who, SearchQuery.on_behalf_of)),
                              (SearchQuestion, SearchQuestion.question_id, (SearchQuestion.question, SearchQuestion.email))):
        found = [i for i, *several in owned(db.query(key, *texts), model, bank_id).yield_per(AT_ONCE) if any(mentions(t, person) for t in several)]
        for start in range(0, len(found), AT_ONCE):
            removed += db.query(model).filter(key.in_(found[start:start + AT_ONCE])).delete(synchronize_session=False)
    return removed
