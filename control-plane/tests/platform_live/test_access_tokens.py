"""Tokens: the key for the writers, and turning tokens back with a reason, a second person and an entry in the ledger."""
import base64
import uuid
from types import SimpleNamespace as Row

import httpx
import pytest

from app.models.governance import TokenOpening
from app.models.platform import Evidence
from app.services.platform import access_tokens

MAIL, WHY = "canary-7431@example.com", {"reason": "Ticket 7, call the customer back"}
REAL = access_tokens.customer_keys is not None  # with the module for keys the real tokens are used


class Fake:
    """Takes the place of ``keys.Fixed`` while that module is on another branch."""

    def token(self, text):
        return "tk1." + base64.urlsafe_b64encode(text.encode()).decode().rstrip("=")

    def open(self, token):
        try:
            raw = token[4:]
            return base64.urlsafe_b64decode(raw + "=" * (-len(raw) % 4)).decode()
        except ValueError as exc:
            raise ValueError("this is not a token of this customer") from exc


@pytest.fixture(autouse=True)
def with_keys(monkeypatch):
    if not REAL:
        monkeypatch.setattr(access_tokens, "customer_keys", Row(tokens=lambda db, bank_id: Fake()))


@pytest.fixture
def people(server, world):
    """Two more administrators and one person without rights, each with a client."""
    from app.auth.jwt import create_access_token
    from app.models.auth import User

    world.module("access")
    made, clients, bank = [], [], uuid.uuid4()
    for name, boss in (("boss", True), ("second", True), ("reader", False)):
        user = User(username=f"{name}-{uuid.uuid4().hex[:6]}", email=f"{uuid.uuid4().hex}@example.com", password_hash="x", is_superuser=boss, is_active=True, bank_id=bank)
        world.db.add(user)
        world.db.flush()
        made.append(user)
        clients.append(httpx.Client(base_url=server + "/api/v1/access/tokens", timeout=30, headers={
            "Authorization": f"Bearer {create_access_token(user_id=user.user_id, username=user.username, is_superuser=boss)}"}))
        clients[-1].user_id = str(user.user_id)
    world.db.commit()
    assert clients[0].put(server + "/api/v1/platform/modules/access", json={"enabled": True, "options": {}}).status_code == 200
    yield clients
    world.db.rollback()
    for client in clients:
        client.close()
    for user in made:
        world.db.delete(world.db.get(User, user.user_id))
    world.db.commit()


def ledger(world):
    world.db.rollback()
    rows = world.db.query(Evidence).filter(Evidence.kind.in_(("token_reader", "tokens_asked", "tokens_decided", "tokens_opened", "tokens_made"))).order_by(Evidence.seq)
    return [r for r in rows]


def test_with_a_second_person(server, world, people):
    boss, second, reader = people
    before = len(ledger(world))
    assert reader.post("/make", json={"values": [MAIL]}).status_code == 403
    assert boss.put(f"/people/{boss.user_id}", json={"alone": True}).status_code == 409, "nobody lets themselves"
    assert reader.put(f"/people/{reader.user_id}", json={}).status_code == 403
    assert boss.put(f"/people/{uuid.uuid4()}", json={}).status_code == 404
    assert boss.put(f"/people/{reader.user_id}", json={}).status_code == 204
    made = reader.post("/make", json={"values": [MAIL]})
    assert made.status_code == 200, made.text
    token = made.json()["values"][0]
    assert token.startswith("tk1.") and MAIL not in token and reader.post("/make", json={"values": [MAIL]}).json()["values"] == [token]

    asked = reader.post("/open", json={"values": [token, token], **WHY}).json()
    assert asked["state"] == "waiting" and asked["values"] is None
    here = f"/openings/{asked['token_opening_id']}"
    assert reader.post(here + "/open").status_code == 409 and reader.post(here + "/decision", json={"approve": True}).status_code == 403
    assert boss.post(here + "/decision", json={"approve": True}).json()["state"] == "approved"
    assert second.post(here + "/open").status_code == 403, "only who asked"
    shown = reader.post(here + "/open")
    assert shown.json()["values"] == [MAIL, MAIL] and shown.headers["cache-control"] == "no-store"
    assert reader.post(here + "/open").status_code == 409, "once"
    row = world.db.query(TokenOpening).one()
    assert row.tokens == [] and row.state == "opened"

    entries = ledger(world)[before:]
    assert [e.kind for e in entries] == ["token_reader", "tokens_made", "tokens_made", "tokens_asked", "tokens_decided", "tokens_opened"]
    assert MAIL not in str([e.body for e in entries]) and token not in str([e.body for e in entries])
    got = reader.get(server + "/api/v1/access/tokens")
    assert got.status_code == 200, (got.url, got.text)
    seen = got.json()
    assert seen["may_open"] and not seen["alone"] and seen["people"] == [] and seen["openings"][0]["state"] == "opened"
    assert boss.get(server + "/api/v1/access/tokens").json()["people"][0]["user_id"] == reader.user_id


def test_alone_and_refused_and_ended(server, world, people):
    boss, second, reader = people
    second.put(f"/people/{reader.user_id}", json={"alone": True})
    token = reader.post("/make", json={"values": [MAIL]}).json()["values"][0]
    assert reader.post("/open", json={"values": [token], "reason": "no"}).status_code == 422
    bad = reader.post("/open", json={"values": [MAIL], **WHY})
    assert bad.status_code == 422 and MAIL not in bad.text
    out = reader.post("/open", json={"values": [token], **WHY}).json()
    assert out["state"] == "opened" and out["values"] == [MAIL]

    second.put(f"/people/{boss.user_id}", json={})
    ident = boss.post("/open", json={"values": [token], **WHY}).json()["token_opening_id"]
    assert boss.post(f"/openings/{ident}/decision", json={"approve": True}).status_code == 409, "not the same person"
    assert second.post(f"/openings/{ident}/decision", json={"approve": False}).json()["state"] == "refused"
    assert boss.post(f"/openings/{ident}/open").status_code == 409
    ident = boss.post("/open", json={"values": [token], **WHY}).json()["token_opening_id"]
    assert second.post(f"/openings/{ident}/decision", json={"approve": True}).status_code == 200
    assert second.delete(f"/people/{boss.user_id}").status_code == 204
    assert boss.post(f"/openings/{ident}/open").status_code == 403, "the right ended before the values were shown"
    world.db.rollback()
    assert all(r.tokens == [] for r in world.db.query(TokenOpening))


def test_what_is_too_old_is_forgotten(server, world, people):
    boss, second, reader = people
    boss.put(f"/people/{reader.user_id}", json={})
    token = reader.post("/make", json={"values": [MAIL]}).json()["values"][0]
    ident = reader.post("/open", json={"values": [token], **WHY}).json()["token_opening_id"]
    world.db.rollback()
    world.db.query(TokenOpening).update({"valid_until": access_tokens.now() - access_tokens.OPENS})
    world.db.commit()
    assert boss.post(f"/openings/{ident}/decision", json={"approve": True}).status_code == 409
    assert reader.get(server + "/api/v1/access/tokens").json()["openings"][0]["state"] == "expired"
    row = world.db.query(TokenOpening).one()
    access_tokens.forget_old(world.db, None)
    world.db.refresh(row)
    assert row.tokens == [token], "of another customer"
    access_tokens.forget_old(world.db, row.bank_id)
    world.db.refresh(row)
    assert row.tokens == [] and row.state == "expired"


def test_the_key_goes_only_to_writers(server, world, people):
    source, dest = world.system("source", "postgresql", {}, {("public", "people"): ["id", "mail"]}), world.system("destination", "postgresql", {})
    stream = {**world.stream("people"), "transform_steps": {"transforms": [{"type": "mask", "column": "mail", "strategy": "token"}]}}
    made = world.api.post("/connections", json={"connection_name": "c", "source_id": str(source.source_id), "destination_id": str(dest.destination_id),
                                                "sync_mode": "cdc", "sync_type": "CDC", "status": "draft", "streams": [stream]})
    assert made.status_code == 201, made.text
    assert people[0].get(server + "/api/v1/access/tokens").json()["columns"] == [], "of another customer"
    listed = world.api.get("/access/tokens").json()
    assert [(c["table_ref"], c["column"]) for c in listed["columns"]] == [("lake.people", "mail")]
    ask = lambda token, ident: httpx.post(f"{server}/api/v1/internal/access/tokens/key", json={"connection_id": ident}, headers={"X-Worker-Token": token})  # noqa: E731
    ident = made.json()["connection_id"]
    assert ask("wrong", ident).status_code == 401 and ask("test-secret", str(uuid.uuid4())).status_code == 404
    if not REAL:
        return
    got = ask("test-secret", ident).json()
    from app.services.keys import Fixed
    people[0].put(f"/people/{people[2].user_id}", json={})
    assert Fixed(base64.b64decode(got["key"])).token(MAIL) == access_tokens._fixed(world.db, None).token(MAIL)
    assert access_tokens._fixed(world.db, None).token(MAIL) != people[2].post("/make", json={"values": [MAIL]}).json()["values"][0], "another customer"
    assert ask("test-secret", ident).json() == got and got["valid_for_seconds"] <= 600


@pytest.mark.skipif(REAL, reason="the module for keys is here")
def test_without_the_module_for_keys(server, world, people, monkeypatch):
    monkeypatch.setattr(access_tokens, "customer_keys", None)
    boss, _, reader = people
    boss.put(f"/people/{reader.user_id}", json={})
    assert boss.get(server + "/api/v1/access/tokens").json()["available"] is False
    out = reader.post("/make", json={"values": [MAIL]})
    assert out.status_code == 409 and "no module for keys" in out.json()["detail"]
