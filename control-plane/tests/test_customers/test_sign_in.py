"""Signing in: the lock of an account, the limit for an address, and rights that end at once."""
from datetime import datetime, timedelta, timezone
from uuid import uuid4

import pytest

from app.auth import sign_in
from app.auth.password import hash_password
from app.config import settings
from app.models.auth import AuditLog, Permission, Role, User

PASSWORD, WRONG = "Canary-pass-1", "not-the-password"
LOGIN, ME, NEW = "/api/v1/auth/login", "/api/v1/auth/me", "Canary-pass-2"


@pytest.fixture
def account(db_session):
    def make(**fields):
        name = f"u-{uuid4().hex[:12]}"
        user = User(**{"username": name, "email": f"{name}@example.com", "password_hash": hash_password(PASSWORD), "bank_id": uuid4(), **fields})
        db_session.add(user)
        db_session.commit()
        return user
    return make


@pytest.fixture
def sign(client):
    def try_it(user, password=PASSWORD, **headers):
        return client.post(LOGIN, json={"username": getattr(user, "username", user), "password": password}, headers=headers)
    return try_it


def bearer(answer):
    return {"Authorization": f"Bearer {answer.json()['access_token']}"}


def told(answer):
    return answer.status_code, answer.json()


def test_a_locked_account_answers_like_a_wrong_password(sign, account):
    user = account()
    wrong = [told(sign(user, WRONG)) for _ in range(5)]
    locked_right, locked_wrong, nobody = told(sign(user)), told(sign(user, WRONG)), told(sign("nobody-of-this-name", WRONG))
    assert {str(a) for a in (*wrong, locked_right, locked_wrong, nobody)} == {str(wrong[0])}
    assert wrong[0][0] == 401


def test_the_password_of_a_locked_account_is_not_even_compared(sign, account, monkeypatch):
    user, compared = account(locked_until=datetime.now(timezone.utc) + timedelta(minutes=5)), []
    real = sign_in.verify_password
    monkeypatch.setattr(sign_in, "verify_password", lambda given, kept: compared.append(kept) or real(given, kept))
    assert sign(user).status_code == 401
    assert user.password_hash not in compared and len(compared) == 1, "the same work, so that the time says nothing"


def test_the_lock_ends(sign, account, db_session):
    user = account(locked_until=datetime.now(timezone.utc) - timedelta(seconds=1), failed_login_attempts="5")
    assert [sign(user, WRONG).status_code for _ in range(4)] == [401] * 4
    assert sign(user).status_code == 200, "after a lock everybody has five attempts again"
    db_session.refresh(user)
    assert user.failed_login_attempts == "0" and user.locked_until is None


def test_the_fifth_attempt_may_be_right(sign, account):
    user = account()
    for _ in range(4):
        sign(user, WRONG)
    assert sign(user).status_code == 200
    for _ in range(4):
        sign(user, WRONG)
    assert sign(user).status_code == 200


def test_attempts_at_the_same_time_all_count(account, session_factory):
    """Each is counted before the password is compared, not after."""
    user = account()
    with session_factory() as one, session_factory() as other:
        assert [sign_in.take_attempt(db, user.user_id) for db in (one, other) * 4] == [True] * 5 + [False] * 3


def test_too_many_from_one_address(sign, account, monkeypatch, db_session):
    """The attempts are kept in the database, so every copy of the API counts them all."""
    monkeypatch.setattr(settings, "SIGN_IN_FAILURES_PER_ADDRESS", 6)
    monkeypatch.setattr("app.api.auth.client_address", lambda request: "198.51.100.8")
    good = account()
    for number in range(6):
        assert sign(f"guess-{number}", WRONG).status_code == 401
    refused = sign(good)
    assert refused.status_code == 429 and int(refused.headers["Retry-After"]) > 0
    kept = db_session.query(AuditLog).filter(AuditLog.action == "login_failed", AuditLog.username.like("guess-%")).all()
    assert len(kept) == 6
    monkeypatch.setattr("app.api.auth.client_address", lambda request: "198.51.100.9")
    assert sign(good).status_code == 200


@pytest.mark.parametrize("peer, proxies, header, address", [
    ("10.0.0.7", 1, "203.0.113.5", "203.0.113.5"),
    ("10.0.0.7", 1, "1.2.3.4, 203.0.113.5", "203.0.113.5"),  # the first part is what the caller claims
    ("10.0.0.7", 2, "1.2.3.4, 203.0.113.5, 10.0.0.9", "203.0.113.5"),
    ("10.0.0.7", 2, "203.0.113.5", "10.0.0.7"),
    ("10.0.0.7", 0, "203.0.113.5", "10.0.0.7"),
    ("10.0.0.7", 1, "no address", "10.0.0.7"),
    ("10.0.0.7", 1, None, "10.0.0.7"),
    ("8.8.4.4", 1, "1.2.3.4", "8.8.4.4"),  # not a proxy of ours: a caller from outside
])
def test_whose_address_counts(monkeypatch, peer, proxies, header, address):
    from starlette.requests import Request
    monkeypatch.setattr(settings, "PROXIES_IN_FRONT", proxies)
    headers = [] if header is None else [(b"x-forwarded-for", header.encode())]
    assert sign_in.client_address(Request({"type": "http", "client": (peer, 1), "headers": headers})) == address


def test_a_name_that_is_the_address_of_somebody_else(sign, account):
    first = account()
    account(username=first.email)
    assert sign(first.email).status_code == 200


# ---------------------------------------------------------------------------
# Rights
# ---------------------------------------------------------------------------

@pytest.fixture
def role(db_session):
    made = Role(role_name=f"r-{uuid4()}", display_name="R", role_level="user")
    permission = db_session.query(Permission).filter_by(permission_name="sources:create").first()
    made.permissions.append(permission or Permission(permission_name="sources:create", display_name="x", resource="sources", action="create"))
    db_session.add(made)
    db_session.commit()
    return made


def test_rights_are_those_of_now_not_of_the_token(client, sign, account, role, db_session):
    user = account(roles=[role])
    headers = bearer(sign(user))
    assert client.get(ME, headers=headers).json()["permissions"] == ["sources:create"]
    other = uuid4()
    user.roles, user.bank_id = [], other
    db_session.commit()
    now = client.get(ME, headers=headers).json()
    assert (now["permissions"], now["roles"], now["bank_id"]) == ([], [], str(other))


def test_a_role_that_was_switched_off_gives_nothing(client, sign, account, role, db_session):
    headers = bearer(sign(account(roles=[role])))
    role.is_active = False
    db_session.commit()
    now = client.get(ME, headers=headers).json()
    assert (now["permissions"], now["roles"]) == ([], [])


def test_the_policy_service_does_not_get_a_role_that_was_switched_off(account, role, db_session):
    from app.services.platform import policy_bundle
    user = account(roles=[role])
    assert [u["roles"] for u in policy_bundle.build(db_session, user.bank_id)["users"]] == [[role.role_name]]
    role.is_active = False
    db_session.commit()
    assert [u["roles"] for u in policy_bundle.build(db_session, user.bank_id)["users"]] == [[]]


def test_tokens_end_with_the_password(client, sign, account):
    user = account()
    first, second = sign(user), sign(user)
    changed = client.post("/api/v1/auth/change-password", headers=bearer(first), json={"current_password": PASSWORD, "new_password": NEW})
    assert changed.status_code == 204, changed.text
    assert [client.get(ME, headers=bearer(answer)).status_code for answer in (first, second)] == [401, 401]
    assert client.post("/api/v1/auth/refresh", json={"refresh_token": second.json()["refresh_token"]}).status_code == 401
    again = sign(user, NEW)
    assert client.get(ME, headers=bearer(again)).status_code == 200
    renewed = client.post("/api/v1/auth/refresh", json={"refresh_token": again.json()["refresh_token"]})
    assert client.get(ME, headers=bearer(renewed)).status_code == 200


# ---------------------------------------------------------------------------
# Accounts without a customer
# ---------------------------------------------------------------------------

def test_a_superuser_assigns_an_account(client, sign, account, sample_source, db_session):
    user, boss = account(bank_id=None), bearer(sign(account(bank_id=None, is_superuser=True)))
    headers, path = bearer(sign(user)), f"/api/v1/auth/users/{user.user_id}/customer"
    refused = client.get("/api/v1/sources", headers=headers)
    assert refused.status_code == 403 and "does not belong to a customer" in refused.json()["detail"]
    assert client.get(ME, headers=headers).status_code == 200, "their own account stays open"
    body = {"bank_id": str(sample_source.bank_id), "sub_tenant_id": str(sample_source.sub_tenant_id)}
    assert client.patch(path, headers=headers, json=body).status_code == 403
    assert client.patch(path, headers=boss, json={"bank_id": None, "sub_tenant_id": body["sub_tenant_id"]}).status_code == 422
    assert client.patch(path, headers=boss, json=body).status_code == 200
    assert client.get("/api/v1/sources", headers=headers).json()["total"] == 1
    assert db_session.query(AuditLog).filter_by(action="user_customer_changed", resource_id=user.user_id).count() == 1
