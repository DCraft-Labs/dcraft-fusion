"""Regression tests for R30: POST /auth/register hardening."""
import asyncio
import sys
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock
from uuid import uuid4

import pytest
from fastapi import HTTPException

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "control-plane"))

from app.api import auth as auth_api
from app.config import settings as app_settings
from app.schemas.auth import UserCreate


def _make_user_create():
    return UserCreate(
        username="attacker",
        email="attacker@example.com",
        password="Password123!",
        first_name="A",
        last_name="B",
        bank_id=str(uuid4()),
        sub_tenant_id=str(uuid4()),
        is_superuser=True,
    )


def test_register_disabled_by_default_anonymous(monkeypatch):
    monkeypatch.setattr(app_settings, "ALLOW_PUBLIC_REGISTRATION", False)
    req = SimpleNamespace(client=SimpleNamespace(host="127.0.0.1"), headers={})
    with pytest.raises(HTTPException) as exc:
        asyncio.run(auth_api.register(_make_user_create(), req, MagicMock()))
    assert exc.value.status_code == 403


def test_register_allows_superuser_when_public_disabled(monkeypatch):
    monkeypatch.setattr(app_settings, "ALLOW_PUBLIC_REGISTRATION", False)
    monkeypatch.setattr(auth_api, "hash_password", lambda p: "hashed")
    monkeypatch.setattr(auth_api, "create_audit_log", lambda **kw: None)
    admin_id = str(uuid4())
    import app.auth.jwt as jwt_mod
    monkeypatch.setattr(jwt_mod, "verify_token", lambda tok: {"sub": admin_id})

    admin_user = SimpleNamespace(user_id=admin_id, is_superuser=True, is_active=True)
    db = MagicMock()
    db.execute.return_value.scalar_one_or_none.side_effect = [admin_user, None, None]
    added = []
    db.add.side_effect = added.append

    req = SimpleNamespace(
        client=SimpleNamespace(host="127.0.0.1"),
        headers={"Authorization": "Bearer valid-admin-token"},
    )
    asyncio.run(auth_api.register(_make_user_create(), req, db))

    assert len(added) == 1
    assert added[0].is_superuser is False
    assert added[0].bank_id is None
    assert added[0].sub_tenant_id is None


def test_register_ignores_privileged_fields_when_public_enabled(monkeypatch):
    monkeypatch.setattr(app_settings, "ALLOW_PUBLIC_REGISTRATION", True)
    monkeypatch.setattr(auth_api, "hash_password", lambda p: "hashed")
    monkeypatch.setattr(auth_api, "create_audit_log", lambda **kw: None)

    db = MagicMock()
    db.execute.return_value.scalar_one_or_none.return_value = None
    added = []
    db.add.side_effect = added.append

    req = SimpleNamespace(client=SimpleNamespace(host="127.0.0.1"), headers={})
    asyncio.run(auth_api.register(_make_user_create(), req, db))

    assert len(added) == 1
    user = added[0]
    assert user.is_superuser is False
    assert user.bank_id is None
    assert user.sub_tenant_id is None
