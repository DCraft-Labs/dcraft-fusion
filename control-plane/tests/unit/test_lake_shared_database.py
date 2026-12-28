"""Two connections and one lake table, against a real PostgreSQL. Set UPKEEP_TEST_DATABASE_URL as for test_upkeep_database.py."""
import os
import sys
from datetime import datetime, timezone
from pathlib import Path
from types import SimpleNamespace
from uuid import uuid4

import pytest

URL = os.environ.get("UPKEEP_TEST_DATABASE_URL")
if not URL:
    pytest.skip("UPKEEP_TEST_DATABASE_URL is not set", allow_module_level=True)
os.environ["DATABASE_URL"] = URL
sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from fastapi import HTTPException  # noqa: E402

from app.database import SessionLocal  # noqa: E402
from app.models.connection import Connection, Stream  # noqa: E402
from app.models.connector import ConnectorDefinition  # noqa: E402
from app.models.source_destination import Destination, Source  # noqa: E402
from app.models.system import Alert  # noqa: E402
from app.services.platform import connect_tables, lake_shared, privacy_known, upkeep_destinations  # noqa: E402
from app.services.platform.privacy_models import KnownCopy  # noqa: E402


class World:
    def __init__(self):
        self.db, self.server = SessionLocal(), f"http://{uuid4().hex}.example.com:19120"
        self.kind = ConnectorDefinition(connector_name=f"lake {uuid4().hex}", connector_type="iceberg", category="destination", latest_version="1")
        self.db.add(self.kind)
        self.db.flush()

    def connection(self, bank, status="active", started=False, uri=None, table="orders"):
        common = {"connector_definition_id": self.kind.connector_id, "connector_version": "1", "bank_id": bank}
        dest = Destination(destination_name="lake", connection_config={"catalog_type": "nessie", "nessie_uri": uri or self.server, "warehouse": "lake"}, **common)
        source = Source(source_name="db", host="h", port=5432, database_name="d", username="u", password_encrypted=b"", **common)
        self.db.add_all([dest, source])
        self.db.flush()
        conn = Connection(connection_name=f"copy {uuid4().hex[:6]}", source_id=source.source_id, destination_id=dest.destination_id, bank_id=bank, status=status, sync_mode="cdc", sync_type="continuous",
                          initial_load_started_at=datetime.now(timezone.utc) if started else None)
        self.db.add(conn)
        self.db.flush()
        self.stream(conn, table)
        return conn

    def stream(self, conn, table):
        stream = Stream(connection_id=conn.connection_id, stream_name=uuid4().hex, source_table_name=f"t{uuid4().hex[:6]}", destination_table_name=table, destination_schema_name="sales",
                        sync_mode="cdc", is_enabled=True)
        self.db.add(stream)
        self.db.flush()
        return stream

    def refuse(self, conn, bank, changed=None):
        connect_tables.refuse_shared(self.db, conn, SimpleNamespace(bank_id=bank, sub_tenant_id=None), changed)

    def alerts(self, conn):
        lake_shared.look(self.db)
        self.db.flush()
        return self.db.query(Alert).filter(Alert.connection_id == conn.connection_id, Alert.alert_type == lake_shared.KIND, Alert.resolved.is_(False)).all()


@pytest.fixture
def world():
    w = World()
    yield w
    w.db.rollback()
    w.db.close()


def test_what_a_deleted_connection_left_is_nothing_for_another_customer(world):
    mine, theirs = uuid4(), uuid4()
    world.connection(mine, started=True).is_deleted = True
    world.connection(mine, table="never").is_deleted = True
    world.db.flush()
    world.refuse(world.connection(mine), mine)
    world.refuse(world.connection(theirs, table="never"), theirs)  # nothing was copied there
    world.db.query(Connection).filter(Connection.bank_id == mine).update({"is_deleted": True})
    with pytest.raises(HTTPException) as exc:
        world.refuse(world.connection(theirs), theirs)
    assert exc.value.status_code == 409 and "cannot be used" in exc.value.detail


def test_the_old_name_of_a_table_is_nothing_for_another_customer(world):
    mine, theirs = uuid4(), uuid4()
    first = world.connection(mine, started=True)
    privacy_known.remember(world.db, mine)
    world.db.query(Stream).filter(Stream.connection_id == first.connection_id).update({"destination_table_name": "orders_new"})
    world.refuse(world.connection(mine), mine)  # their own rows
    world.db.query(Connection).filter(Connection.bank_id == mine).update({"status": "draft"})  # so only the old copy is left
    world.refuse(world.connection(theirs, uri=f"http://{uuid4().hex}.example.com:19120"), theirs)  # another lake
    second = world.connection(theirs)
    with pytest.raises(HTTPException) as exc:
        world.refuse(second, theirs)
    assert exc.value.status_code == 409 and "cannot be used" in exc.value.detail
    world.db.query(KnownCopy).filter(KnownCopy.bank_id == mine).update({"gone_at": datetime.now(timezone.utc)})
    world.refuse(second, theirs)  # somebody said that the old rows are gone


def test_a_second_writer_is_refused(world):
    mine, theirs = uuid4(), uuid4()
    first = world.connection(mine)
    for uri in (None, world.server + "/api/v2/", world.server.replace("http://", "HTTP://").upper().replace("HTTP", "http")):
        with pytest.raises(HTTPException) as exc:
            world.refuse(world.connection(mine, uri=uri), mine)
        assert exc.value.status_code == 409 and first.connection_name in exc.value.detail
        world.db.query(Connection).filter(Connection.connection_id != first.connection_id, Connection.bank_id == mine).update({"is_deleted": True})
    with pytest.raises(HTTPException) as exc:
        world.refuse(world.connection(theirs), theirs)
    assert exc.value.detail == "The table name sales.orders cannot be used at this destination. Choose another schema or table name."
    world.refuse(world.connection(theirs, table="invoices"), theirs)
    world.refuse(world.connection(theirs, uri="http://other.example.com:19120"), theirs)
    world.refuse(world.connection(theirs, status="draft"), theirs)


def test_one_connection_may_fill_a_table_from_several(world):
    bank = uuid4()
    conn = world.connection(bank)
    world.refuse(conn, bank, [world.stream(conn, "orders")])


def test_those_that_run_go_on_and_people_are_told(world):
    mine, theirs = uuid4(), uuid4()
    first, second = world.connection(mine, started=True), world.connection(theirs, started=True)
    world.refuse(second, theirs)  # paused and started again
    with pytest.raises(HTTPException):  # but nothing new
        world.stream(first, "bills")
        world.refuse(second, theirs, [world.stream(second, "bills")])
    for conn, other in ((first, second), (second, first)):
        (alert,) = world.alerts(conn)
        assert "sales.orders" in alert.message and other.connection_name not in alert.message and str(other.bank_id) not in alert.message
    third = world.connection(mine, started=True)
    assert third.connection_name in world.alerts(first)[0].message
    assert "sales.orders" in upkeep_destinations.shared_tables(world.db, first.connection_id)
    second.is_deleted = third.is_deleted = True
    world.db.flush()
    assert world.alerts(first) == []
