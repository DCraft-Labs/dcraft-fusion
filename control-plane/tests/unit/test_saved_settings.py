"""Saving settings on sources.

Uses real ORM objects with the database session faked, so a field the model
does not have, or a JSON change SQLAlchemy would not notice, fails here.
"""
import asyncio
import uuid
from datetime import datetime
from unittest.mock import MagicMock

from sqlalchemy import inspect
from sqlalchemy.orm.attributes import set_committed_value

from app.models.connector import ConnectorDefinition
from app.models.source_destination import Source
from app.services import source_assignment

NOW = datetime(2026, 12, 24, 12, 0, 0)


def run(coroutine):
    return asyncio.run(coroutine)


def stored(model, **columns):
    """An object as it looks after being loaded: nothing marked as changed."""
    obj = model()
    for name, value in columns.items():
        set_committed_value(obj, name, value)
    return obj


def changed(obj, column):
    return inspect(obj).attrs[column].history.has_changes()


def test_rebalance_records_the_assigned_worker():
    source = stored(Source, source_id=uuid.uuid4(), config={})
    set_committed_value(source, "connector_definition",
                        stored(ConnectorDefinition, connector_type="mysql"))
    db = MagicMock()
    db.query.return_value.options.return_value.filter.return_value.all.return_value = [source]

    source_assignment._rebalance(db, "mysql", "cdc-worker-mysql", 1)

    assert source.config["assigned_worker_id"] == "cdc-worker-mysql-0"
    assert changed(source, "config")
