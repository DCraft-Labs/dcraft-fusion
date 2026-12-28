"""Dependencies shared by the platform routes."""
from __future__ import annotations

import hmac
from typing import Optional

from fastapi import Depends, Header, HTTPException, status
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, get_current_user
from app.auth.scope import of_customer, of_part
from app.config import settings
from app.database import get_db
from app.models.platform import ModuleSetting


def scoped(query, model, user: CurrentUser):
    """Limit a query to the caller's customer. A superuser without one sees only unowned rows."""
    return query.filter(of_customer(model, user))


def scoped_part(query, model, user: CurrentUser):
    """For rows that belong to a part of a customer, such as sources. A superuser sees every part."""
    return query.filter(of_customer(model, user) if user.is_superuser else of_part(model, user))


def actor(user: CurrentUser) -> str:
    return f"user:{user.user_id}"


def module_enabled(module: str):
    """Refuse a module's routes until it is switched on for the customer."""

    def check(user: CurrentUser = Depends(get_current_user), db: Session = Depends(get_db)) -> CurrentUser:
        setting = scoped(db.query(ModuleSetting), ModuleSetting, user).filter(ModuleSetting.module == module).first()
        if setting is None or not setting.enabled:
            raise HTTPException(status.HTTP_409_CONFLICT, detail=f"The {module} module is switched off")
        return user

    return check


def worker_token(x_worker_token: Optional[str] = Header(None)) -> None:
    """Like the CDC workers' check, but an unset secret is accepted only in development:
    these routes hand out policies and accept evidence."""
    secret = settings.WORKER_SHARED_SECRET
    if not secret:
        if settings.APP_ENV == "development":
            return
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="WORKER_SHARED_SECRET is not set")
    if not x_worker_token or not hmac.compare_digest(x_worker_token.encode(), secret.encode()):
        raise HTTPException(status.HTTP_401_UNAUTHORIZED, detail="Invalid worker token")
