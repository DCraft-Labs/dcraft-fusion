"""Prepares a new installation at start-up: connector types, the ready-made roles and the first administrator.

Nothing here creates sample data or a known password. The first administrator comes from
``ADMIN_USERNAME``, ``ADMIN_EMAIL`` and ``ADMIN_PASSWORD`` and is only created while there are
no users. An existing installation is left as it is.
"""
from __future__ import annotations

import logging

from sqlalchemy import text
from sqlalchemy.orm import Session

from app.auth.password import hash_password
from app.auth.ready_roles import add_ready_roles
from app.config import settings
from app.connectors import ALL as DESCRIBED  # "connectors" is also a file in this package
from app.models.auth import Role, User
from app.models.connector import ConnectorDefinition
from app.schemas.auth import UserCreate
from app.seed.connectors import CONNECTORS

logger = logging.getLogger(__name__)

_LOCK = 7_301_122_401  # any fixed number: one process at a time prepares the database
# Earlier versions created an administrator with this password hash, which is public.
_PUBLIC_HASH = "$2b$12$DnILea2s7A9Jq7rPYNtdieWK3vWLQ4Aljlq2/SkJqQIuw17KKtdHO"
_status = "not_run"


def get_seed_status() -> str:
    """``applied``, ``skipped`` (nothing to do), ``needs_admin``, ``unsafe_admin``, ``not_applied`` or ``not_run``."""
    return _status


def run_seed(db: Session) -> None:
    """Never raises: the API must start so that the problem can be looked at."""
    global _status
    try:
        db.execute(text("SELECT pg_advisory_xact_lock(:key)"), {"key": _LOCK})
        added = _connectors(db) + add_ready_roles(db)
        _status = _administrator(db) or ("applied" if added else "skipped")
        db.commit()
    except Exception as exc:  # noqa: BLE001
        db.rollback()
        _status = "not_applied"
        # A validation error quotes its input, which holds the password, so only the type is logged.
        logger.error("First start: could not prepare the database (%s)", type(exc).__name__)


def _connectors(db: Session) -> int:
    """Add the types that are missing. A type that somebody changed or switched off stays as it is."""
    # "postgres" and "postgresql" name the same system.
    known = {(c, t.replace("postgresql", "postgres")) for c, t in
             db.query(ConnectorDefinition.category, ConnectorDefinition.connector_type)}
    names = {n for (n,) in db.query(ConnectorDefinition.connector_name)}
    new = [c for c in CONNECTORS + _described()
           if (c["category"], c["connector_type"].replace("postgresql", "postgres")) not in known and c["connector_name"] not in names]
    db.add_all(ConnectorDefinition(latest_version="1.0.0", supports_full_refresh=True, is_active=True, **c) for c in new)
    if new:
        logger.info("Added %d connector types", len(new))
    return len(new)


def _described() -> list:
    """Rows for the connectors of the connect service (app/connectors)."""
    return [{
        "connector_name": c.name if c.category == "source" else f"{c.name} (destination)",
        "connector_type": c.connector_type, "category": c.category, "default_config": {},
        "required_fields": [f.key for f in c.fields if f.required], "optional_fields": [f.key for f in c.fields if not f.required],
        "supports_cdc": True, "supports_incremental": True, "default_resource_limits": {},
    } for c in DESCRIBED]


def _administrator(db: Session) -> str:
    """Create the first administrator. Returns a status, or an empty string when nothing was needed."""
    if db.query(User.user_id).first():
        if db.query(User.user_id).filter(User.password_hash == _PUBLIC_HASH, User.is_active.is_(True)).first():
            logger.critical("An active administrator still has the password from the public source code. Change it now.")
            return "unsafe_admin"
        return ""
    if not settings.ADMIN_PASSWORD:
        logger.warning("There are no users. Set ADMIN_USERNAME, ADMIN_EMAIL and ADMIN_PASSWORD and start again.")
        return "needs_admin"
    asked = UserCreate(username=settings.ADMIN_USERNAME, email=settings.ADMIN_EMAIL, password=settings.ADMIN_PASSWORD,
                       is_superuser=True)
    role = db.query(Role).filter(Role.role_name == "superadmin").first()
    if role is None:
        role = Role(role_name="superadmin", display_name="Super Admin", role_level="superadmin",
                    description="Full system access", is_active=True, is_system_role=True)
        db.add(role)
    db.add(User(username=asked.username, email=str(asked.email), password_hash=hash_password(asked.password),
                full_name=asked.username, is_active=True, is_superuser=True, is_email_verified=True, roles=[role]))
    logger.info("First start: created the administrator")
    return "applied"
