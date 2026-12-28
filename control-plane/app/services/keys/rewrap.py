"""Moves stored secrets of a customer from one key to another: when they start or stop to hold their own key, and for
each secret that is saved while they do.

A stored secret is recognised by its form, wherever it stands: in a column of its own or inside a JSON value. So a
new kind of secret is covered without a list that somebody has to keep.
"""
from __future__ import annotations

import json
import re
import time
from typing import Any, Dict, Iterable, List, Optional
from uuid import UUID

from cryptography.fernet import InvalidToken
from sqlalchemy import event, inspect, text
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.orm import Session, UOWTransaction
from sqlalchemy.types import JSON, String, Text, TypeDecorator

from app.models.base import BaseModel
from app.services.keys import store
from app.utils import crypto
from app.utils.stored_secrets import SealedJSON

_FERNET = r"gAAAA[A-Za-z0-9_-]{60,}={0,2}"
ANY = re.compile(rf"{_FERNET}|{store.TOKEN.pattern}")
SKIP = {"key_references", "customer_data_keys", "person_keys", "key_readers"}  # what holds the keys themselves
# With the addresses of alerts under the customer's key, nobody could be told that this key does not work.
SKIP |= {"notification_channels"}
# Long lists of what happened. No code writes a secret there, and looking through them would take long.
SKIP |= {"evidence", "evidence_heads", "access_log", "audit_logs", "query_decisions", "warehouse_queries", "search_queries", "event_dead_letter_queue",
         "redis_stream_tracking", "platform_jobs", "findings", "alerts", "resource_usage", "resource_quota_violations", "lake_table_stats",
         "lake_table_facts", "suppressed_people", "table_schemas", "cost_spend", "personal_scans", "customers"}


def _columns(table: Any) -> Dict[str, str]:
    """Columns that can hold a secret, with the type to write them back."""
    out = {}
    for c in table.columns:
        kind = c.type.impl if isinstance(c.type, TypeDecorator) else c.type
        if isinstance(kind, (JSONB, JSON)):
            out[c.name] = "jsonb" if isinstance(kind, JSONB) else "json"
        elif isinstance(kind, Text) or isinstance(kind, String) and (kind.length is None or kind.length >= 200):
            out[c.name] = "text"
    return out


def tables() -> List[Any]:
    return [t for t in BaseModel.metadata.sorted_tables
            if "bank_id" in t.columns and t.name not in SKIP and len(t.primary_key.columns) == 1 and _columns(t)]


def moved(value: str, to: Optional[UUID]) -> str:
    """``value`` with every secret in it sealed with the data key ``to``, or with ENCRYPTION_KEY when it is None."""

    def one(found: re.Match) -> str:
        old = found[0]
        if to is not None and old.startswith(f"{store.PREFIX}{to.hex}.") or to is None and not old.startswith(store.PREFIX):
            return old
        try:
            plain = crypto.decrypt_secret(old)
        except InvalidToken:
            return old  # not ours, or already lost: leave it as it is
        return store.seal_with(to, plain) if to is not None else crypto.encrypt_secret(plain)

    return ANY.sub(one, value)


def _row(db: Session, table: Any, key: Any, to: Optional[UUID]) -> bool:
    """Rewrite one row. Whoever changes it at the same time wins."""
    columns, pk = _columns(table), next(iter(table.primary_key.columns)).name
    found = db.execute(text(f'SELECT {", ".join(f"""{chr(34)}{c}{chr(34)}::text""" for c in columns)} FROM "{table.name}" WHERE "{pk}" = :pk FOR UPDATE'),
                       {"pk": key}).first()
    changed = False
    for (name, kind), old in zip(columns.items(), found or ()):
        new = moved(old, to) if old else old
        if new != old:
            db.execute(text(f'UPDATE "{table.name}" SET "{name}" = CAST(:new AS {kind}) WHERE "{pk}" = :pk'), {"new": new, "pk": key})
            changed = True
    return changed


def waiting(db: Session, bank_id: Optional[UUID], to: Optional[UUID], most: int = 200) -> Iterable[tuple]:
    """(table, primary key) of rows with a secret that is not sealed with ``to`` yet."""
    for table in tables():
        pk = next(iter(table.primary_key.columns)).name
        whole = " || ' ' || ".join(f"""coalesce("{c}"::text, '')""" for c in _columns(table))
        wanted = r"gAAAA[A-Za-z0-9_-]{60}|ck1\.(?!" + to.hex + r")[0-9a-f]{32}\." if to is not None else r"ck1\.[0-9a-f]{32}\."
        rows = db.execute(text(f"""SELECT "{pk}" FROM "{table.name}" WHERE bank_id IS NOT DISTINCT FROM CAST(:bank AS uuid) AND ({whole}) ~ :wanted LIMIT :most"""),
                          {"bank": bank_id, "wanted": wanted, "most": most}).scalars().all()
        for key in rows:
            yield table, key


def move_all(db: Session, bank_id: Optional[UUID], to: Optional[UUID], seconds: float) -> bool:
    """Move the stored secrets of a customer, some at a time. Commits. True when nothing is left to move."""
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        found = list(waiting(db, bank_id, to))
        changed = 0
        with store.using(db):
            for table, key in found:
                changed += _row(db, table, key, to)
        db.commit()
        if not changed:  # what is left has the form of a secret but is none of ours
            return True
    return False


@event.listens_for(Session, "after_flush")
def _new_secrets(db: Session, _: UOWTransaction) -> None:
    """A secret that was just saved is sealed with the customer's own key in the same transaction."""
    for row in [*db.new, *db.dirty]:
        table, bank = getattr(row, "__table__", None), getattr(row, "bank_id", None)
        if table is None or bank is None or table.name in SKIP or table not in _watched() or not _may_hold(row, table):
            continue
        to = store.own_key(db, bank)
        if to is not None:
            with store.using(db):
                _row(db, table, inspect(type(row)).primary_key_from_instance(row)[0], to)


def _may_hold(row: Any, table: Any) -> bool:
    """Whether the row can hold a secret, without asking the database."""
    values = {inspect(type(row)).get_property_by_column(c).key: c for c in table.columns if c.name in _columns(table)}
    return any(isinstance(c.type, SealedJSON) or "gAAAA" in (v if isinstance(v, str) else json.dumps(v, default=str))
               for k, c in values.items() if (v := row.__dict__.get(k)))


_tables: List[Any] = []


def _watched() -> List[Any]:
    if not _tables:
        _tables.extend(tables())
    return _tables
