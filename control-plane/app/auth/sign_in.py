"""Guessing passwords: the lock of an account, and the limit for an address.

Both are kept in the database, so all copies of the API count together. Whether an account exists, is
locked or got a wrong password, the answer and the work are the same.
"""
from __future__ import annotations

import ipaddress
import logging
from datetime import datetime, timedelta, timezone
from functools import lru_cache
from typing import Optional

from fastapi import HTTPException, Request, status
from sqlalchemy import Integer, String, case, cast, func, or_, update
from sqlalchemy.orm import Session

from app.auth.password import hash_password, verify_password
from app.config import settings
from app.models.auth import AuditLog, User

log = logging.getLogger(__name__)

ATTEMPTS, LOCKED_FOR = 5, timedelta(minutes=30)
ADDRESS_WINDOW = timedelta(minutes=15)
REFUSED = "Invalid credentials. After 5 wrong passwords in a row an account is locked for 30 minutes."


def _now() -> datetime:
    return datetime.now(timezone.utc)


def _address(text: str) -> Optional[ipaddress._BaseAddress]:
    try:
        return ipaddress.ip_address(text.strip())
    except ValueError:
        return None


def client_address(request: Request) -> Optional[str]:
    """Where the caller sits. Behind our own proxies that is what the outermost of them wrote down.

    Everybody can send an X-Forwarded-For, and each proxy adds the address it was called from at the
    end. So only as many parts from the end count as there are proxies, and only if a proxy asks.
    """
    peer = request.client.host if request.client else None
    seen, count = _address(peer or ""), settings.PROXIES_IN_FRONT
    if count > 0 and seen is not None and not seen.is_global:
        parts = ",".join(request.headers.getlist("x-forwarded-for")).split(",")
        found = _address(parts[-count]) if len(parts) >= count else None
        if found is not None:
            return str(found)
    return peer


def refuse_busy_address(db: Session, address: Optional[str]) -> None:
    """Stops trying one password on many accounts, which no lock of an account notices."""
    most = settings.SIGN_IN_FAILURES_PER_ADDRESS
    if not address or most <= 0:
        return
    failed = db.query(func.count(AuditLog.log_id)).filter(
        AuditLog.action == "login_failed", AuditLog.ip_address == address, AuditLog.created_at > _now() - ADDRESS_WINDOW).scalar()
    if failed >= most:
        log.warning("sign-in refused: %d failed attempts from one address in %s", failed, ADDRESS_WINDOW)
        raise HTTPException(status.HTTP_429_TOO_MANY_REQUESTS, headers={"Retry-After": str(int(ADDRESS_WINDOW.total_seconds()))},
                            detail="Too many failed sign-ins from your network. Try again in 15 minutes.")


def take_attempt(db: Session, user_id) -> bool:
    """Counts an attempt before the password is compared, so that many at once do not get more than
    five. The fifth locks the account at once; ``clear_attempts`` opens it if the password was right."""
    now = _now()
    number = case((User.locked_until.isnot(None), 1), else_=cast(User.failed_login_attempts, Integer) + 1)
    taken = db.execute(
        update(User).where(User.user_id == user_id, or_(User.locked_until.is_(None), User.locked_until <= now))
        .values(failed_login_attempts=cast(number, String), locked_until=case((number >= ATTEMPTS, now + LOCKED_FOR), else_=None))
        .execution_options(synchronize_session=False)).rowcount == 1
    db.commit()
    return taken


def clear_attempts(user: User) -> None:
    """The caller commits."""
    user.failed_login_attempts, user.locked_until = "0", None


@lru_cache(maxsize=1)
def _nobodys_hash() -> str:
    return hash_password("nobody has this password")


def password_is_right(db: Session, user: Optional[User], password: str) -> Optional[str]:
    """None when it is; otherwise why not, for the audit log only."""
    if user is not None and take_attempt(db, user.user_id):
        db.refresh(user)
        return None if verify_password(password, user.password_hash) else "invalid_password"
    verify_password(password, _nobodys_hash())  # takes as long as a real comparison
    return "user_not_found" if user is None else "account_locked"
