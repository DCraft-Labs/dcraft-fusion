"""Who may change what the access rules rest on."""
from __future__ import annotations

from fastapi import Depends, HTTPException, status
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, get_current_user
from app.auth.rbac import has_permission
from app.database import get_db
from app.models.directory import Directory


async def may_set_rules(user: CurrentUser = Depends(get_current_user), db: Session = Depends(get_db)) -> bool:
    return user.is_superuser or await has_permission(db, user.user_id, "platform:write")


def keep_directory(db: Session, source_id, allowed: bool) -> None:
    """The groups of a directory in use decide who sees which data. So whoever may only change
    sources cannot point it at another company's directory, or remove it."""
    if not allowed and db.query(Directory).filter(Directory.source_id == source_id).first() is not None:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="This directory decides who is in which group for the access "
                            "rules. Only somebody who may change rules (platform:write) can change or delete it")
