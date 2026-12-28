"""The warning about large transactions: when it comes, and that the server's counter is read as expected."""
import os
import uuid
from contextlib import contextmanager
from urllib.parse import urlsplit

import psycopg2
import pytest

from app.api.platform import capture_sources as api
from app.models.capture_choices import CaptureSourceSettings
from app.models.system import Alert
from app.services.platform import capture_server as server, capture_slots
from tests.unit.capture_db import needs_db, world  # noqa: F401

MB = 1024 ** 2


@needs_db
def test_warns_when_much_was_written_to_disk_since_the_last_look(world, monkeypatch):  # noqa: F811
    source_id = world.source("postgres")
    world.connection(source_id, world.destination(), source_table_name="people")
    slot = server.slots_of(source_id)[0]
    state = server.SlotState("pgoutput", "app", True, True, 1, "reserved", 0)
    total = [500 * MB]

    @contextmanager
    def connect(_source):
        yield None

    monkeypatch.setattr(server, "connect", connect)
    monkeypatch.setattr(server, "read", lambda conn, names: {slot.name: state})
    monkeypatch.setattr(server, "spilled", lambda conn, names: {slot.name: total[0]})

    def look(more: int = 0):
        total[0] += more
        capture_slots.measure(world.db, source_id)
        return world.db.query(Alert).filter(Alert.alert_type == capture_slots.SPILLED).all()

    assert look(900 * MB) == [], "off unless somebody asks for it"
    world.db.add(CaptureSourceSettings(source_id=source_id, spill_alert_bytes=100 * MB))
    world.db.commit()
    assert look() == [], "what was written before is not news"
    assert look(50 * MB) == []
    first = look(200 * MB)
    assert len(first) == 1 and "0.2 GB" in first[0].message and not first[0].resolved
    assert len(look()) == 1 and not look()[0].resolved, "it happened, so only a person closes it"
    first[0].resolved = True
    world.db.commit()
    assert len(look(200 * MB)) == 1, "not opened again while large transactions go on"
    look()
    assert len(look(200 * MB)) == 2


@needs_db
def test_only_postgresql_has_the_setting(world):  # noqa: F811
    world.app.include_router(api.router)
    mysql, postgres = world.source("mysql"), world.source("postgres")
    body = {"spill_alert_bytes": 100 * MB}
    assert world.http.put(f"/sources/{mysql}/reading", json=body).status_code == 422
    saved = world.http.put(f"/sources/{postgres}/reading", json=body)
    assert saved.status_code == 200 and saved.json()["spill_alert_bytes"] == 100 * MB and saved.json()["can_warn_of_spill"], saved.text


@needs_db
def test_the_counter_of_a_real_server():
    """With a test server that has wal_level=logical. Read with a login that may replicate and nothing else."""
    url = os.environ["CAPTURE_TEST_DATABASE_URL"]
    admin = psycopg2.connect(url)
    admin.autocommit = True
    cur = admin.cursor()
    cur.execute("SELECT current_setting('wal_level')")
    if cur.fetchone()[0] != "logical":
        pytest.skip("the test server needs wal_level=logical")
    name, secret = "spill_" + uuid.uuid4().hex[:8], uuid.uuid4().hex
    parts = urlsplit(url)
    cur.execute(f"CREATE ROLE {name} LOGIN REPLICATION PASSWORD %s", (secret,))
    try:
        cur.execute("SELECT pg_create_logical_replication_slot(%s, 'test_decoding')", (name,))
        cur.execute(f"CREATE TABLE {name} (t text)")
        cur.execute(f"INSERT INTO {name} SELECT repeat('x', 200) FROM generate_series(1, 5000)")
        cur.execute("SET logical_decoding_work_mem = '64kB'")
        cur.execute("SELECT count(*) FROM pg_logical_slot_get_changes(%s, NULL, NULL)", (name,))
        reader = psycopg2.connect(host=parts.hostname, port=parts.port, dbname=parts.path[1:], user=name, password=secret)
        try:
            assert server.spilled(reader, [name, "not_there"])[name] > 500_000
        finally:
            reader.close()
    finally:
        cur.execute("SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = %s", (name,))
        cur.execute(f"DROP TABLE IF EXISTS {name}")
        cur.execute(f"DROP ROLE {name}")
        admin.close()
