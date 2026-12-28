"""An administrator can add people, give them a role and a customer, and take all of it away again."""
import uuid

import pytest
from fastapi.testclient import TestClient

from app.auth.password import hash_password
from app.auth.ready_roles import ROLES, add_ready_roles
from app.models.auth import AuditLog, Permission, Role, User
from app.models.platform import ModuleSetting

PASSWORD, OTHER = "Right-horse-1", "Other-horse-2"


@pytest.fixture
def ask(db):
    """``ask(who, method, path, body)`` signs that person in with their password first."""
    from app.database import get_db
    from app.main import app
    add_ready_roles(db)
    db.add(User(username="root", email="root@example.com", password_hash=hash_password(PASSWORD), is_active=True, is_superuser=True))
    db.commit()
    app.dependency_overrides[get_db] = lambda: db
    client = TestClient(app)

    def call(who, method, path, body=None, password=PASSWORD):
        got = client.post("/api/v1/auth/login", json={"username": who, "password": password})
        if got.status_code != 200:
            return got
        return client.request(method, f"/api/v1{path}", json=body, headers={"authorization": f"Bearer {got.json()['access_token']}"})
    yield call
    app.dependency_overrides.clear()


def add(ask, name, **more):
    got = ask("root", "POST", "/people", {"username": name, "email": f"{name}@example.com", "password": PASSWORD, **more})
    assert got.status_code == 201, got.text
    return got.json()


def test_every_permission_that_a_route_asks_for_is_in_a_role():
    """Otherwise only administrators can use that route."""
    from tests.test_customers.test_every_route import permission_names
    assert set(permission_names()) - {"admin"} == {p for *_, names in ROLES.values() for p in names}


def test_ready_roles_are_added_once_and_leave_others_alone(db):
    mine = Role(role_name="viewer", display_name="Mine", role_level="user")
    db.add(mine)
    db.flush()
    assert add_ready_roles(db) == len(ROLES) - 1 and mine.permissions == []
    db.flush()
    assert add_ready_roles(db) == 0
    names = [p.permission_name for p in db.query(Permission)]
    assert len(names) == len(set(names))


def test_a_new_person_may_do_what_the_role_says(ask, db):
    customer = ask("root", "POST", "/people/customers", {"name": " North Bank "}).json()
    assert customer["name"] == "North Bank"
    db.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=uuid.UUID(customer["bank_id"])))
    db.commit()
    anna = add(ask, "anna", bank_id=customer["bank_id"], roles=["viewer"], first_name="Anna")
    assert (anna["name"], anna["roles"], anna["is_superuser"]) == ("Anna", ["viewer"], False)
    assert ask("anna", "GET", "/sources").status_code == 200
    assert ask("anna", "POST", "/privacy/erasures", {"person": "x@y.test", "reason": "asked"}).status_code == 403
    changed = ask("root", "PATCH", f"/people/{anna['user_id']}", {"roles": ["erasure_requester"]}).json()
    assert changed["roles"] == ["erasure_requester"] and changed["bank_id"] == customer["bank_id"], "only what is sent changes"
    assert ask("anna", "POST", "/privacy/erasures", {"person": "x@y.test", "reason": "asked"}).status_code != 403
    assert [c["people"] for c in ask("root", "GET", "/people/customers").json() if c["name"] == "North Bank"] == [1]
    assert {a.action for a in db.query(AuditLog).filter(AuditLog.resource_id == uuid.UUID(anna["user_id"]))} >= {"user_added", "user_rights_changed"}


def test_only_administrators_see_or_change_people(ask, db):
    customer = ask("root", "POST", "/people/customers", {"name": "South"}).json()["bank_id"]
    ben = add(ask, "ben", bank_id=customer, roles=list(ROLES))
    for method, path, body in (("GET", "/people", None), ("GET", "/people/roles", None), ("GET", "/people/customers", None),
                               ("POST", "/people/customers", {"name": "x"}), ("PUT", f"/people/customers/{customer}", {"name": "x"}),
                               ("PATCH", f"/people/{ben['user_id']}", {"is_superuser": True}),
                               ("POST", f"/people/{ben['user_id']}/password", {"password": OTHER})):
        assert ask("ben", method, path, body).status_code == 403, path


def test_a_second_administrator_and_nobody_locks_themselves_out(ask, db):
    root = db.query(User).filter(User.username == "root").one()
    for body in ({"is_superuser": False}, {"is_active": False}):
        assert ask("root", "PATCH", f"/people/{root.user_id}", body).status_code == 409
    second = add(ask, "second", is_superuser=True)
    assert ask("second", "GET", "/people").status_code == 200
    assert ask("second", "PATCH", f"/people/{root.user_id}", {"is_superuser": False}).status_code == 200
    assert ask("root", "GET", "/people").status_code == 403
    assert ask("second", "PATCH", f"/people/{second['user_id']}", {"is_active": False}).status_code == 409


def test_disabling_and_a_new_password_end_every_sign_in(ask, db):
    carl = add(ask, "carl", is_superuser=True)
    me = f"/people/{carl['user_id']}"
    assert ask("root", "POST", f"{me}/password", {"password": "alllowercase1"}).status_code == 422
    assert ask("root", "POST", f"{me}/password", {"password": OTHER}).status_code == 204
    assert ask("carl", "GET", "/people").status_code == 401
    assert ask("carl", "GET", "/people", password=OTHER).status_code == 200
    assert ask("carl", "POST", f"{me}/password", {"password": PASSWORD}, password=OTHER).status_code == 409
    assert ask("root", "PATCH", me, {"is_active": False}).json()["is_active"] is False
    assert ask("carl", "GET", "/people", password=OTHER).status_code == 403
    assert "password" not in ask("root", "GET", "/people").text


def test_what_is_refused(ask):
    add(ask, "dora")
    same = {"username": "DORA", "email": "new@example.com", "password": PASSWORD}
    assert ask("root", "POST", "/people", same).status_code == 409
    assert ask("root", "POST", "/people", {**same, "username": "dora2", "email": "Dora@example.com"}).status_code == 409
    assert ask("root", "POST", "/people", {**same, "username": "dora2", "roles": ["superadmin"]}).status_code == 422
    assert ask("root", "POST", "/people", {**same, "username": "dora2", "bank_id": str(uuid.uuid4())}).status_code == 422
    assert ask("root", "PATCH", f"/people/{uuid.uuid4()}", {"is_active": True}).status_code == 404
    assert ask("root", "POST", "/people/customers", {"name": "East"}).status_code == 201
    assert ask("root", "POST", "/people/customers", {"name": "east"}).status_code == 409
    assert ask("root", "POST", "/people/customers", {"name": "  "}).status_code == 422


def test_a_customer_that_only_had_an_id_gets_a_name(ask, world, db):
    world.destination("iceberg")
    db.commit()
    assert {"bank_id": str(world.bank), "name": None, "people": 0} in ask("root", "GET", "/people/customers").json()
    assert ask("root", "PUT", f"/people/customers/{world.bank}", {"name": "West"}).json()["name"] == "West"
    assert ask("root", "PUT", f"/people/customers/{uuid.uuid4()}", {"name": "Nobody"}).status_code == 404


def test_customers_use_the_capacity_that_an_administrator_set_up(ask):
    """The console asks this on every screen. Nobody but an administrator can set it up, so nobody else may be stuck on it."""
    customer = ask("root", "POST", "/people/customers", {"name": "North"}).json()["bank_id"]
    add(ask, "eve", bank_id=customer, roles=["editor"])
    size = {"total_cpu_min_millis": 1000, "total_cpu_max_millis": 8000, "total_memory_min_mi": 1024, "total_memory_max_mi": 16384,
            "instance_type": "m5.xlarge", "instance_count": 4, "pool_scope": "dedicated"}
    assert ask("eve", "GET", "/resource-config").json()["resource_configured"] is False
    assert ask("eve", "PUT", "/resource-config", size).status_code == 403
    unknown = f"/connections/{uuid.uuid4()}/admission-preview"
    assert ask("eve", "POST", unknown, {}).status_code == 412
    assert ask("root", "PUT", "/resource-config", size).status_code == 200
    seen = ask("eve", "GET", "/resource-config").json()
    assert seen["resource_configured"] is True and seen["total_cpu_max_millis"] is None, "the figures stay with the administrators"
    assert ask("eve", "POST", unknown, {}).status_code == 404


def test_a_person_of_the_installation_sees_what_belongs_to_no_customer(ask, db):
    """The company that runs the product for itself needs no customer, and still gives people only their role."""
    db.add(ModuleSetting(module="privacy", enabled=True, options={}, bank_id=None))
    db.commit()
    carl = add(ask, "carl", roles=["viewer"])
    assert carl["of_installation"] is False and ask("carl", "GET", "/sources").status_code == 403, "nobody gets it by itself"
    path = f"/people/{carl['user_id']}"
    assert ask("root", "PATCH", path, {"of_installation": True}).json()["of_installation"] is True
    assert ask("carl", "GET", "/sources").status_code == 200
    assert ask("carl", "POST", "/privacy/erasures", {"person": "x@y.test", "reason": "asked"}).status_code == 403, "the role still decides"
    assert ask("carl", "GET", "/people").status_code == 403
    customer = ask("root", "POST", "/people/customers", {"name": "West"}).json()["bank_id"]
    assert ask("root", "PATCH", path, {"bank_id": customer, "of_installation": True}).status_code == 422
    moved = ask("root", "PATCH", path, {"bank_id": customer}).json()
    assert (moved["bank_id"], moved["of_installation"]) == (customer, False)
    back = ask("root", "PATCH", path, {"of_installation": True}).json()
    assert (back["bank_id"], back["of_installation"]) == (None, True)
    logged = [a.details for a in db.query(AuditLog).filter(AuditLog.action == "user_rights_changed", AuditLog.resource_id == uuid.UUID(carl["user_id"]))]
    assert any(d["after"]["of_installation"] for d in logged)


def test_options_of_a_module_stay_when_they_are_not_sent(ask):
    path = "/platform/modules/cost"
    assert ask("root", "PUT", path, {"enabled": True, "options": {"engines": {"trino": {"usd_per_tb": 5}}}}).status_code == 200
    off = ask("root", "PUT", path, {"enabled": False}).json()
    assert off["enabled"] is False and off["options"] == {"engines": {"trino": {"usd_per_tb": 5}}}
    assert ask("root", "PUT", path, {"enabled": True, "options": {}}).json()["options"] == {}, "sent and empty means empty"
