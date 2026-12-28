"""Lets one process at a time do a piece of background work.

The API runs as several processes per pod. A Postgres lock tells them apart; it is freed when
the transaction ends, also when the process dies.
"""
from contextlib import contextmanager
from typing import Iterator

from sqlalchemy import text

from app.database import engine


@contextmanager
def only_one(name: str) -> Iterator[bool]:
    """True for the process that holds the lock until the block ends, False for all others."""
    with engine.begin() as connection:
        yield bool(connection.execute(
            text("SELECT pg_try_advisory_xact_lock(hashtext(:name))"), {"name": name}).scalar())
