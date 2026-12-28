"""One erasure in systems outside, through everything that really runs: this control plane over HTTP, the connect service, and a
PostgreSQL source, Redis and Kafka.

It needs what test_privacy_live.py needs, and in PRIVACY_LIVE_TEST also
"outside": {"postgres": {"host", "port", "username", "password", "database"}, "redis": {"host", "port"}, "kafka": "127.0.0.1:29092"}.
The schema live_shop of the database and database 11 of Redis are replaced.
"""
import uuid

import pytest
from sqlalchemy import create_engine, text

from tests.test_platform.test_privacy_live import ANNA, BERT, LIVE, own_engine, running, until  # noqa: F401

AT = (LIVE or {}).get("outside")
pytestmark = pytest.mark.skipif(not AT, reason='PRIVACY_LIVE_TEST has no "outside"')
ERASER = "live-eraser-canary"


@pytest.fixture
def shop():
    p = AT["postgres"]
    engine = create_engine(f"postgresql://{p['username']}:{p['password']}@{p['host']}:{p['port']}/{p['database']}", isolation_level="AUTOCOMMIT")

    def ask(query):
        with engine.connect() as c:
            done = c.exec_driver_sql(query)
            return [tuple(r) for r in done] if done.returns_rows else None

    ask("DROP SCHEMA IF EXISTS live_shop CASCADE")
    if ask("SELECT 1 FROM pg_roles WHERE rolname = 'live_eraser'"):
        ask("DROP OWNED BY live_eraser")
    for line in ("DROP ROLE IF EXISTS live_eraser", f"CREATE ROLE live_eraser LOGIN PASSWORD '{ERASER}'", "CREATE SCHEMA live_shop",
                 "CREATE TABLE live_shop.customers (id int PRIMARY KEY, mail text)",
                 "CREATE TABLE live_shop.orders (id int PRIMARY KEY, customer int REFERENCES live_shop.customers ON DELETE CASCADE)",
                 f"INSERT INTO live_shop.customers VALUES (1, '{ANNA}'), (2, '{BERT}')", "INSERT INTO live_shop.orders VALUES (10, 1), (11, 1), (12, 2)",
                 "GRANT USAGE ON SCHEMA live_shop TO live_eraser", "GRANT SELECT, DELETE ON ALL TABLES IN SCHEMA live_shop TO live_eraser"):
        ask(line)
    yield ask
    ask("DROP SCHEMA live_shop CASCADE")
    ask("DROP OWNED BY live_eraser")
    ask("DROP ROLE live_eraser")
    engine.dispose()


def test_places_outside(running, shop):  # noqa: F811
    import redis

    from app.models.auth import User
    from app.models.platform import ErasureRequest, Evidence
    from app.models.source_destination import Source
    from app.services.platform import privacy, privacy_certificate
    from app.services.platform.privacy_models import RequestFacts
    from app.utils.crypto import encrypt_secret

    s, w, db, pg = running, running.world, running.db, AT["postgres"]
    cache = redis.Redis(host=AT["redis"]["host"], port=AT["redis"]["port"], db=11, decode_responses=True)
    cache.flushdb()
    cache.set(f"profile:{ANNA}", "x")
    cache.set(f"profile:{BERT}", "x")
    conn = w.connect(w.destination("iceberg"))
    w.columns(conn, "id", "mail")
    w.person_key("mail")
    source = db.get(Source, conn.source_id)
    source.connector_definition_id = w.kind("postgresql", "source")
    source.host, source.port, source.database_name, source.username = pg["host"], pg["port"], pg["database"], pg["username"]
    source.password_encrypted, source.ssl_enabled = encrypt_secret(pg["password"]), False
    for who, name in ((w.user, "asker"), (w.approver, "owner")):
        w.add(User(user_id=who, username=f"{name}-{who}", email=f"{who}@example.test", password_hash="x", bank_id=w.bank))
    stream = w.add(Source(source_name=f"k-{uuid.uuid4().hex[:6]}", connector_definition_id=w.kind("kafka", "source"), connector_version="1", bank_id=w.bank, host="", port=0, database_name="", username="", password_encrypted="",
                          config={"connect": {"brokers": AT["kafka"], "tls": False}})) if AT.get("kafka") else None
    db.commit()

    def place(name, way, **setup):
        made = s.call("approves", "POST", "/privacy/places", {"name": name, "kind": "other", "how": None, "responsible_id": str(w.approver)})
        s.call("approves", "PUT", f"/privacy/places/{made['privacy_place_id']}/setup", {"way": way, **setup})

    items = [{"schema": "live_shop", "name": "customers", "column": "mail"}]
    place("shop", "database", source_id=str(source.source_id), username="live_eraser", password=ERASER, items=items)
    place("owner of the shop", "task", source_id=str(source.source_id), items=items)
    place("profiles", "redis", settings={**AT["redis"], "database": 11}, items=[{"type": "key", "name": "profile:{person}"}])
    if stream:
        place("topics", "kafka", source_id=str(stream.source_id), items=[{"name": "live-people"}])

    def checked():
        s.rounds()
        states = {p["name"]: (p["state"], p["reason"]) for p in s.call("asks", "GET", "/privacy/places")}
        return states if "checking" not in {a for a, _ in states.values()} else None

    states = until(checked, "the logins are tried")
    assert {n: st for n, (st, _) in states.items()} == {"shop": "working", "owner of the shop": None, "profiles": "working", **({"topics": "working"} if stream else {})}, states

    req = w.request(ANNA)
    db.commit()

    def tasks():
        s.rounds()
        return {t["name"]: t for t in s.call("asks", "GET", f"/privacy/confirmations?erasure_request_id={req.erasure_request_id}")}

    def reaches(name, *wanted):
        def look():
            t = tasks().get(name)
            assert not t or t["state"] != "stuck" or "stuck" in wanted, t
            return t if t and t["state"] in wanted else None
        return until(look, f"{name} is {wanted}", 90)

    waiting = reaches("shop", "to_approve")
    assert {(p["name"], p["rows"], p["effect"]) for p in waiting["parts"]} == {("live_shop.customers", 1, "delete"), ("live_shop.orders", 2, "cascade")}
    reaches("profiles", "done")
    assert cache.keys() == [f"profile:{BERT}"]
    # The owner says that it is done, but it is not.
    task = tasks()["owner of the shop"]
    s.call("approves", "POST", f"/privacy/confirmations/{task['privacy_confirmation_id']}", {"outcome": "removed"})
    assert "still there" in until(lambda: (t := tasks()["owner of the shop"])["state"] == "open" and t["error"], "the owner is told")
    assert len(shop("SELECT * FROM live_shop.customers")) == 2, "nothing goes before the approval"
    cache.set(f"profile:{ANNA}", "written again by the shop")
    s.call("approves", "POST", f"/privacy/confirmations/{waiting['privacy_confirmation_id']}/approve", {"looked_at": waiting["looked_at"]})
    reaches("shop", "done")
    assert shop("SELECT mail FROM live_shop.customers") == [(BERT,)] and shop("SELECT id FROM live_shop.orders") == [(12,)]
    s.call("approves", "POST", f"/privacy/confirmations/{task['privacy_confirmation_id']}", {"outcome": "removed"})
    reaches("owner of the shop", "done")
    until(lambda: tasks()["profiles"]["state"] == "done" and cache.keys() == [f"profile:{BERT}"], "the cache is erased again after the source")
    if stream:
        reaches("topics", "done", "waiting")
    db.expire_all()
    places = {p["place"]: p for p in privacy_certificate.build(db, db.get(ErasureRequest, req.erasure_request_id))["places"]["places"]}
    assert {places[n]["state"] for n in ("shop", "owner of the shop", "profiles")} == {"erased"} and all("looked again" in places[n]["how_we_know"] for n in ("shop", "profiles"))
    assert db.get(RequestFacts, req.erasure_request_id).person_for_places is None or stream and tasks()["topics"]["state"] == "waiting"
    said = s.log() + " ".join(b for (b,) in db.query(Evidence.body)) + str(tasks())
    assert ERASER not in said and pg["password"] not in said and ANNA.lower() not in said.lower() and privacy.person_hash(ANNA)
