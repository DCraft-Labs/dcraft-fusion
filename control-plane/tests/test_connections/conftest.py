"""Fixtures of the connections API tests. The shared ones are in tests/api_fixtures.py."""
import pytest

from app.models.connection import Connection, Stream

from ..api_fixtures import *  # noqa: F401,F403
from ..api_fixtures import bank_of


@pytest.fixture
def make_connection(db_session, sample_source, sample_destination, sample_tenant):
    def make(status, **fields):
        connection = Connection(**{
            "connection_name": f"Orders to reporting ({status})", "source_id": sample_source.source_id,
            "destination_id": sample_destination.destination_id, "sync_mode": "cdc", "sync_type": "CDC",
            "status": status, "sub_tenant_id": sample_tenant,
            "bank_id": bank_of(fields.get("sub_tenant_id", sample_tenant)), **fields})
        db_session.add(connection)
        db_session.commit()
        return connection
    return make


@pytest.fixture
def sample_connection(make_connection):
    return make_connection("active")


@pytest.fixture
def sample_stream(db_session, sample_connection):
    stream = Stream(
        connection_id=sample_connection.connection_id, stream_name="users", sync_mode="cdc",
        source_schema_name="shop", source_table_name="users",
        destination_schema_name="public", destination_table_name="users", primary_keys=["id"])
    db_session.add(stream)
    db_session.commit()
    return stream
