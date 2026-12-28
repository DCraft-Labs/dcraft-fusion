"""No route shows or changes what belongs to another customer.

The test calls every route of the application as the administrator of one customer, with the IDs of
another. A new route is called too: if it forgets the filter, this fails.
"""
import json
from uuid import uuid4

import pytest

from app.auth.jwt import create_access_token
from app.auth.password import hash_password
from app.main import app
from app.models.auth import Permission, Role, User
from app.models.connection import Connection
from app.models.platform import ModuleSetting
from app.models.resource_config import ResourceConfig
from app.models.source_destination import Destination, Source
from tests.test_customers.bodies import BODIES, DIALS, OPEN
from tests.test_customers.everything import CANARY, Caller, Everything

NORTH, SOUTH = uuid4(), uuid4()
MODULES = ("privacy", "upkeep", "cost", "access", "residency", "search")


def routes():
    return sorted((method, route.path) for route in app.routes if hasattr(route, "dependant") for method in route.methods - {"HEAD"})


def dependencies(dependant):
    for part in dependant.dependencies:
        yield part.call
        yield from dependencies(part)


def asking(*names):
    """The routes that use one of these functions to learn who asks."""
    return sorted((method, r.path) for r in app.routes if hasattr(r, "dependant") for method in r.methods - {"HEAD"}
                  if {getattr(call, "__name__", "") for call in dependencies(r.dependant)} & set(names))


def permission_names():
    """Every permission that a route asks for: the names are kept by the function that require_permission returns."""
    for route in app.routes:
        for call in dependencies(route.dependant) if hasattr(route, "dependant") else ():
            for cell in getattr(call, "__closure__", None) or () if "require_" in getattr(call, "__qualname__", "") else ():
                yield from [cell.cell_contents] if isinstance(cell.cell_contents, str) else cell.cell_contents


GUARDED = sorted(asking("get_current_user"), key=lambda route: route[0] == "DELETE")  # those last: they can take away what others need
# For what concerns only the account itself: also open to an account without a customer.
OWN_ACCOUNT = asking("get_signed_in_user")


def test_a_route_without_a_sign_in_is_meant_to_have_none():
    """The others are for the services, which show the worker token, or are listed one by one."""
    guarded = {*GUARDED, *OWN_ACCOUNT, *asking("worker_token", "_verify_worker_token")}
    unknown = [f"{m} {p}" for m, p in routes() if (m, p) not in guarded and f"{m} {p}" not in OPEN]
    assert not unknown, f"These ask nobody who they are. Add get_current_user, or name them in OPEN and say why: {unknown}"


@pytest.fixture
def person(db_session):
    """Signs somebody in who may do everything a role can allow."""
    for name in set(permission_names()) - {p.permission_name for p in db_session.query(Permission)}:
        db_session.add(Permission(permission_name=name, display_name=name, resource=name.partition(":")[0], action=name.partition(":")[2]))
    db_session.commit()

    def make(bank=None, sub=None, superuser=False, own=False):
        role = Role(role_name=f"r-{uuid4()}", display_name="Everything", role_level="bank_admin", permissions=db_session.query(Permission).all())
        name = f"u-{uuid4().hex}"
        user = User(username=name, email=f"{name}@example.com", password_hash=hash_password("something"),
                    bank_id=bank, sub_tenant_id=sub, is_superuser=superuser, of_installation=own, roles=[role])
        db_session.add(user)
        switched = {m for (m,) in db_session.query(ModuleSetting.module).filter(ModuleSetting.bank_id == bank)}
        for module in set(MODULES) - switched if bank or own else ():
            db_session.add(ModuleSetting(module=module, enabled=True, options={}, bank_id=bank))
        if bank and not db_session.query(ResourceConfig).filter(ResourceConfig.bank_id == bank).count():
            db_session.add(ResourceConfig(bank_id=bank, resource_configured=True, instance_type="m", instance_count=1, total_cpu_min_millis=1,
                                          total_cpu_max_millis=64_000, total_memory_min_mi=1, total_memory_max_mi=64_000))
        db_session.commit()
        return {"Authorization": f"Bearer {create_access_token(user.user_id, name, bank_id=bank, sub_tenant_id=sub)}"}
    return make


@pytest.fixture
def connector_ids(make_connector):
    return {"sources": make_connector("source", "mysql").connector_id, "destinations": make_connector("destination", "postgresql").connector_id,
            "connector_versions": uuid4()}


def problems(client, headers, theirs, document, dialled):
    """What a stranger got out of the routes: canaries, changed rows, or a call that says nothing."""
    caller, found, before = Caller(document, theirs.ids, BODIES), [], theirs.state()
    for method, path in GUARDED + OWN_ACCOUNT:
        dialled.clear()
        answer = caller.call(client, method, path, headers)
        said = answer.text
        if CANARY in said.replace("canary_ns.canary_table", ""):
            found.append(f"{method} {path} shows it: {answer.status_code} {said[:160]}")
        elif answer.status_code >= 500 and f"{method} {path}" not in DIALS:
            found.append(f"{method} {path} falls over: {answer.status_code} {said[:160]}")
        elif answer.status_code == 422 and isinstance(answer.json().get("detail"), list):
            found.append(f"{method} {path} was not really asked, give it a body in bodies.py: {json.dumps(answer.json()['detail'])[:300]}")
        if dialled and f"{method} {path}" not in DIALS:
            found.append(f"{method} {path} tried to reach another computer: {answer.status_code}")
        if method != "GET":
            after = theirs.state()
            changed = [name for name in before if any(theirs.owns(line) for line in before[name] - after[name])]
            if changed:
                found.append(f"{method} {path} changed {', '.join(changed)}: {answer.status_code}")
            kept = [name for name in before if name != "audit_logs" and any(theirs.owns(line) for line in after[name] - before[name])]
            if kept and not changed:
                found.append(f"{method} {path} kept their ID in {', '.join(kept)}: {answer.status_code}")
            before = after
    return found


@pytest.mark.parametrize("owner", ["another customer", "nobody"])
def test_no_route_reaches_what_belongs_to(owner, client, db_session, person, connector_ids, document, dialled):
    """Neither customer has parts here: that both have no part must not make them the same."""
    theirs = Everything(db_session, uuid4() if owner == "another customer" else None, connector_ids)
    found = problems(client, person(bank=uuid4()), theirs, document, dialled)
    assert not found, "\n" + "\n".join(found)


def test_somebody_of_the_installation_reaches_no_customer(client, db_session, person, connector_ids, document, dialled):
    theirs = Everything(db_session, uuid4(), connector_ids)
    found = problems(client, person(own=True), theirs, document, dialled)
    assert not found, "\n" + "\n".join(found)


@pytest.fixture(scope="module")
def document():
    return app.openapi()


def test_an_account_without_a_customer_reaches_nothing(client, db_session, person, connector_ids, document):
    """As /register makes them. What a superuser made belongs to no customer either."""
    theirs, headers, let_in = Everything(db_session, None, connector_ids), person(), []
    caller = Caller(document, theirs.ids, BODIES)
    for method, path in GUARDED:
        answer = caller.call(client, method, path, headers)
        if answer.status_code != 403:
            let_in.append(f"{method} {path}: {answer.status_code} {answer.text[:100]}")
    assert not let_in, "\n" + "\n".join(let_in)


# What belongs to one part of a customer. The rest of the platform is set up for the customer as a whole.
OF_A_PART = ("/connections", "/sources", "/destinations", "/schema-evolution", "/dlq", "/capture")


def test_no_route_reaches_what_belongs_to_another_part(client, db_session, person, connector_ids, document, dialled):
    bank = uuid4()
    theirs = Everything(db_session, bank, connector_ids)
    for row in db_session.query(Connection).filter(Connection.bank_id == bank).all() + [
            r for model in (Source, Destination) for r in db_session.query(model).filter(model.bank_id == bank)]:
        row.sub_tenant_id = NORTH
    db_session.commit()
    found = [line for line in problems(client, person(bank=bank, sub=SOUTH), theirs, document, dialled)
             if line.split()[1].startswith(tuple(f"/api/v1{area}" for area in OF_A_PART))]
    assert not found, "\n" + "\n".join(found)
