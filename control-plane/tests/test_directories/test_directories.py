"""Okta and Entra as directories for access rules, against PostgreSQL."""
from datetime import datetime, timedelta, timezone

import pytest

from app.models.auth import Permission, Role, User
from app.models.directory import Directory, DirectoryPerson
from app.models.system import Alert
from app.services.platform import directories


def at(**ago):
    return (datetime.now(timezone.utc) - timedelta(**ago)).isoformat()


@pytest.fixture
def entra(make_connector, make_source, bank):
    return make_source(make_connector("source", "entra"), source_name="People", bank_id=bank, config={"connect": {"tenant_id": "t", "client_secret": "sealed-elsewhere"}})


@pytest.fixture
def may_set_rules(db_session, admin_headers, sample_tenant):
    """Gives the person behind ``admin_headers`` the right to change rules."""
    name = "platform:write"
    right = db_session.query(Permission).filter_by(permission_name=name).first() or Permission(
        permission_name=name, display_name=name, resource="platform", action="write")
    role = db_session.query(User).filter(User.sub_tenant_id == sample_tenant).order_by(User.created_at).first().roles[0]
    role.permissions.append(right)
    db_session.commit()

    def take_away():
        role.permissions.remove(right)
        db_session.commit()
    return take_away


@pytest.fixture
def used(client, admin_headers, entra, may_set_rules):
    out = client.put(f"/api/v1/connect/directories/{entra.source_id}", json={"used": True}, headers=admin_headers)
    assert out.status_code == 200 and out.json()["used"] and not out.json()["usable"], out.text
    return entra


def send(worker, source, people, mark, gone=(), whole=True, run="run-one-1"):
    path = f"/directories/{source.source_id}"
    assert worker("POST", path + "/hold", run=run).status_code == 204
    rows = [{"id": i, "email": e, "groups": g} for i, e, g in people]
    assert worker("POST", path + "/people", run=run, gone=list(gone), people=rows, mark=mark).status_code == 204
    out = worker("POST", path + "/done", run=run, mark=mark, whole=whole, people=len(rows), groups=2, groups_hidden=1, worst_seconds=31.5)
    assert out.status_code == 204, out.text


def groups(db, source):
    db.expire_all()
    found = directories.for_bundle(db, source.bank_id)
    return None if found is None else found["people"]


def test_a_person_leaves_a_group(client, worker, db_session, used, admin_headers):
    assert [d["source_id"] for d in worker("GET", "/directories").json()] == [str(used.source_id)]
    assert groups(db_session, used) == {}  # in use but never read: nobody is in any group
    send(worker, used, [("1", "ann@x.com", ["g1", "g2"]), ("2", "bob@x.com", ["g1"]), ("3", "two@x.com", ["g1"]), ("4", "two@x.com", ["g2"])], at(seconds=9))
    # Two accounts with one address: nobody can tell which one asks.
    assert groups(db_session, used) == {"ann@x.com": ["g1", "g2"], "bob@x.com": ["g1"]}
    send(worker, used, [("1", "ann@x.com", ["g2"])], at(seconds=5), gone=["2"], whole=False)
    assert groups(db_session, used) == {"ann@x.com": ["g2"]}
    # After a start everything comes again, and who is not named is forgotten.
    send(worker, used, [("1", "ann@x.com", ["g2"])], at(seconds=1))
    assert groups(db_session, used) == {"ann@x.com": ["g2"]}
    shown = client.get("/api/v1/connect/directories", headers=admin_headers).json()[0]
    assert shown["usable"] and shown["people"] == 1 and shown["groups_hidden"] == 1 and shown["worst_seconds"] == 31.5
    path = f"/api/v1/connect/directories/{used.source_id}"
    assert client.post(path + "/who", json={"email": "Ann@X.com"}, headers=admin_headers).json() == {"known": True, "groups": ["g2"]}
    assert client.post(path + "/who", json={"email": "eve@x.com"}, headers=admin_headers).json() == {"known": False, "groups": []}


def test_who_may_only_change_sources_cannot_change_who_is_in_which_group(client, db_session, admin_headers, entra, may_set_rules):
    use, source = f"/api/v1/connect/directories/{entra.source_id}", f"/api/v1/connect/sources/{entra.source_id}"
    other_tenant = {"settings": {"tenant_id": "mine", "client_id": "c", "client_secret": "s"}}
    may_set_rules()
    assert client.put(use, json={"used": True}, headers=admin_headers).status_code == 403
    assert db_session.query(Directory).count() == 0
    assert client.patch(source, json=other_tenant, headers=admin_headers).status_code != 403  # nobody's rights depend on it

    db_session.add(Directory(source_id=entra.source_id, bank_id=entra.bank_id))
    db_session.commit()
    before = dict(entra.config)
    assert client.put(use, json={"used": False}, headers=admin_headers).status_code == 403
    out = client.patch(source, json=other_tenant, headers=admin_headers)
    assert out.status_code == 403 and "access rules" in out.json()["detail"]
    out = client.delete(f"/api/v1/sources/{entra.source_id}", headers=admin_headers)
    assert out.status_code == 403 and "access rules" in out.json()["detail"]
    db_session.expire_all()
    assert entra.config == before and not entra.is_deleted and db_session.query(Directory).count() == 1
    assert client.patch(source, json={"name": "A better name"}, headers=admin_headers).status_code == 200


def test_the_policy_service_hears_about_disabled_agents(db_session, used):
    """Without this it takes a disabled agent for an unknown application, which stands for its user."""
    from app.models.platform import Agent
    from app.services.platform import policy_bundle

    owner = db_session.query(User.user_id).filter(User.bank_id == used.bank_id).scalar()
    for subject, status in (("bot", "active"), ("old", "disabled")):
        db_session.add(Agent(name=subject, external_subject=subject, purpose="p", owner_user_id=owner, status=status, bank_id=used.bank_id))
    db_session.commit()
    bundle = policy_bundle.build(db_session, used.bank_id)
    assert [a["subject"] for a in bundle["agents"]] == ["bot"] and bundle["disabled_agents"] == ["old"]


def test_the_policy_service_gets_the_groups(worker, db_session, used):
    """Without this field nothing fails: the old groups of the tokens would simply count again."""
    from app.services.platform import policy_bundle

    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=9))
    before = policy_bundle.build(db_session, used.bank_id)
    assert before["directory"] == {"people": {"ann@x.com": ["g1"]}}
    send(worker, used, [("1", "ann@x.com", [])], at(seconds=1), whole=False)
    db_session.expire_all()
    after = policy_bundle.build(db_session, used.bank_id)
    assert after["directory"] == {"people": {"ann@x.com": []}} and after["etag"] != before["etag"]
    assert policy_bundle.build(db_session, None)["directory"] is None


def test_an_unchanged_reading_does_not_build_everything_again(worker, db_session, used):
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=9))
    before = db_session.query(Directory.version).scalar()
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=1))
    assert db_session.query(Directory.version).scalar() == before


def test_a_directory_that_is_not_read_any_more_gives_nothing(worker, db_session, used):
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(minutes=14))
    assert worker("POST", f"/directories/{used.source_id}/failed", run="run-one-1", reason="the key is not valid any more").status_code == 204
    alert = db_session.query(Alert).filter(Alert.alert_type == directories.ALERT, Alert.resolved.is_(False)).one()
    assert alert.severity == "warning" and "not valid" in alert.message and groups(db_session, used) == {"ann@x.com": ["g1"]}
    db_session.query(Directory).update({"as_of": datetime.now(timezone.utc) - timedelta(minutes=16)})
    db_session.commit()
    assert groups(db_session, used) == {}
    directories.look(db_session)
    db_session.refresh(alert)
    assert alert.severity == "critical" and "nobody" in alert.message
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=1))
    db_session.refresh(alert)
    assert alert.resolved and groups(db_session, used) == {"ann@x.com": ["g1"]}


def test_switching_off_and_deleting_forget_the_people(client, worker, db_session, used, admin_headers):
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=1))
    out = client.put(f"/api/v1/connect/directories/{used.source_id}", json={"used": False}, headers=admin_headers)
    assert out.status_code == 200 and not out.json()["used"]
    assert db_session.query(DirectoryPerson).count() == 0 and groups(db_session, used) is None
    assert worker("POST", f"/directories/{used.source_id}/people", run="run-one-1", gone=[], people=[], mark=at()).status_code == 404
    client.put(f"/api/v1/connect/directories/{used.source_id}", json={"used": True}, headers=admin_headers)
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=1))
    used.is_deleted = True
    db_session.commit()
    assert groups(db_session, used) is None
    directories.look(db_session)
    assert db_session.query(DirectoryPerson).count() == 0


def test_who_may(client, db_session, worker, used, stranger_headers, user_headers, sample_source, admin_headers):
    path = f"/api/v1/connect/directories/{used.source_id}"
    assert client.put(path, json={"used": False}, headers=stranger_headers).status_code == 403
    assert client.put(path, json={"used": False}, headers=user_headers).status_code == 403
    assert client.post(path + "/who", json={"email": "a@x.com"}, headers=user_headers).status_code == 403
    assert client.get("/api/v1/connect/directories", headers=stranger_headers).json() == []
    assert client.put(f"/api/v1/connect/directories/{sample_source.source_id}", json={"used": True}, headers=admin_headers).status_code == 404
    assert client.get("/api/v1/internal/directories").status_code == 401
    for role in db_session.query(Role).all():  # with the right to change rules it is still not theirs
        role.permissions = list({*role.permissions, db_session.query(Permission).filter_by(permission_name="platform:write").one()})
    db_session.commit()
    assert client.put(path, json={"used": False}, headers=stranger_headers).status_code == 404


def test_the_delay_of_rights_is_shown(client, worker, entra, admin_headers):
    path = f"/api/v1/connect/sources/{entra.source_id}/rights"
    assert client.get(path, headers=admin_headers).json()["parts"] == []
    state = {"source": {"rights": {"people": {"from": at(seconds=40), "worst_seconds": 33.2, "rounds": 7}, "waiting": 2}, "texts": {"files": 9, "no_text_found": 2}}}
    assert worker("PUT", f"/connect/sources/{entra.source_id}/state", state=state, epoch=1).status_code == 204
    out = client.get(path, headers=admin_headers).json()
    assert out["parts"][0]["worst_seconds"] == 33.2 and 40 <= out["parts"][0]["age_seconds"] < 60
    assert out["texts"]["no_text_found"] == 2
    assert out["folders_waiting"] == 2 and "Microsoft" in out["vendor"]["note"]


def test_only_one_connect_service_writes(worker, db_session, used):
    """Two at once would each forget the people that the other one just named."""
    path = f"/directories/{used.source_id}"
    send(worker, used, [("1", "ann@x.com", ["g1"])], at(seconds=9))
    for what, body in {"hold": {}, "people": {"gone": ["1"], "people": []}, "failed": {"reason": "x"}, "release": {},
                       "done": {"mark": at(seconds=1), "whole": True, "people": 0, "groups": 0, "groups_hidden": 0, "worst_seconds": 1}}.items():
        assert worker("POST", f"{path}/{what}", run="run-two-2", **body).status_code == 409, what
    assert groups(db_session, used) == {"ann@x.com": ["g1"]}
    # The first one is silent for too long: the second takes over, and what the first still sends is refused.
    db_session.query(Directory).update({"reader_at": datetime.now(timezone.utc) - timedelta(seconds=61)})
    db_session.commit()
    send(worker, used, [("1", "ann@x.com", ["g2"])], at(seconds=1), run="run-two-2")
    assert worker("POST", path + "/people", run="run-one-1", gone=["1"], people=[]).status_code == 409
    assert groups(db_session, used) == {"ann@x.com": ["g2"]}
    # One that ends says so, and nobody has to wait.
    assert worker("POST", path + "/release", run="run-two-2").status_code == 204
    assert worker("POST", path + "/hold", run="run-one-1").status_code == 204
