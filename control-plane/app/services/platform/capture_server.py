"""Replication slots on a PostgreSQL source: their names, their state, and dropping them.

Only the two exact names made from a source's id are ever touched.
"""
from __future__ import annotations

import re
from contextlib import contextmanager
from dataclasses import dataclass
from typing import Any, Dict, Iterator, List, Optional, Tuple

import psycopg2
from psycopg2 import errors, sql

from app.models.source_destination import Source
from app.utils import db_tls
from app.utils.db_tester import pg_address
from app.utils.ssh_tunnel import source_tunnel


@dataclass(frozen=True)
class SlotName:
    name: str
    plugin: str
    has_publication: bool  # the publication has the name of the slot


@dataclass(frozen=True)
class SlotState:
    plugin: Optional[str]
    database: Optional[str]
    here: bool  # belongs to the database this connection is in
    is_active: bool
    active_pid: Optional[int]
    wal_status: Optional[str]  # PostgreSQL 13 and later
    held_bytes: Optional[int]


class CannotDrop(Exception):
    """The slot is still there, with the reason."""


class PublicationLeft(Exception):
    """The slot is gone, but its publication could not be dropped."""


def slots_of(source_id: Any) -> Tuple[SlotName, SlotName]:
    """Must match ``object_name`` in cdc-worker-rust/src/postgres/setup.rs and ``_slot_name``
    in cdc-workers/connectors/postgres.py."""
    text = str(source_id).lower()
    rust = "fusion_rs_" + re.sub(r"[^a-z0-9]", "_", text)
    python = "fusion_" + re.sub(r"[^a-z0-9]", "", text)[:20]
    return SlotName(rust, "pgoutput", True), SlotName(python, "wal2json", False)


@contextmanager
def connect(source: Source) -> Iterator[Any]:
    from app.api.sources import _decrypt_password

    with (source_tunnel(source.ssh_config, source.host, source.port) as (host, port),
          db_tls.postgres(source.ssl_enabled, source.ssl_config) as tls):
        conn = psycopg2.connect(
            **pg_address(source.host, host, port), dbname=source.database_name, user=source.username,
            password=_decrypt_password(source.password_encrypted), connect_timeout=10,
            application_name="fusion-slot-check", **tls,
        )
        try:
            conn.autocommit = True
            with conn.cursor() as cur:
                cur.execute("SET statement_timeout = '10s'")
                cur.execute("SET lock_timeout = '5s'")
            yield conn
        finally:
            conn.close()


def read(conn: Any, names: List[str]) -> Dict[str, SlotState]:
    """The state of each of these slots that exists."""
    with conn.cursor() as cur:
        cur.execute(
            "SELECT to_jsonb(s), s.database = current_database(), "
            "  pg_wal_lsn_diff(CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn() "
            "                  ELSE pg_current_wal_lsn() END, s.restart_lsn)::bigint "
            "FROM pg_replication_slots s WHERE s.slot_name::text = ANY(%s)",
            (names,),
        )
        rows = cur.fetchall()
    return {
        slot["slot_name"]: SlotState(
            plugin=slot.get("plugin"), database=slot.get("database"), here=bool(here),
            is_active=bool(slot.get("active")), active_pid=slot.get("active_pid"),
            wal_status=slot.get("wal_status"), held_bytes=held if held is None else max(held, 0),
        )
        for slot, here, held in rows
    }


def spilled(conn: Any, names: List[str]) -> Optional[Dict[str, int]]:
    """How many bytes the log reader of each slot has written to disk so far, because a transaction did not
    fit in logical_decoding_work_mem. None: the server cannot say (before PostgreSQL 14)."""
    with conn.cursor() as cur:
        cur.execute("SELECT to_regclass('pg_catalog.pg_stat_replication_slots') IS NOT NULL")
        if not cur.fetchone()[0]:
            return None
        cur.execute("SELECT slot_name, spill_bytes FROM pg_stat_replication_slots WHERE slot_name::text = ANY(%s)", (names,))
        return {name: int(count or 0) for name, count in cur.fetchall()}


def stop_reader(conn: Any, state: SlotState) -> None:
    """Ends the connection that reads the slot, which has to be one of our own login or of a role we belong to."""
    if state.is_active and state.active_pid:
        with conn.cursor() as cur:
            cur.execute("SELECT pg_terminate_backend(%s)", (state.active_pid,))
            for _ in range(20):
                cur.execute("SELECT 1 FROM pg_replication_slots WHERE active_pid = %s", (state.active_pid,))
                if cur.fetchone() is None:
                    return
                cur.execute("SELECT pg_sleep(0.25)")


def drop_slot(conn: Any, slot: SlotName, state: SlotState) -> None:
    if not state.here:
        raise CannotDrop(f"the slot was made in database {state.database}, and only a connection to that one can drop it")
    if state.is_active:
        raise CannotDrop(f"the slot is still in use by server process {state.active_pid}")
    with conn.cursor() as cur:
        try:
            cur.execute("SELECT pg_drop_replication_slot(%s)", (slot.name,))
        except errors.ObjectInUse as exc:
            raise CannotDrop("the slot is still in use") from exc
        except errors.UndefinedObject:
            pass  # someone else dropped it just now


def drop_publication(conn: Any, slot: SlotName) -> None:
    if slot.has_publication:
        try:
            with conn.cursor() as cur:
                cur.execute(sql.SQL("DROP PUBLICATION IF EXISTS {}").format(sql.Identifier(slot.name)))
        except psycopg2.Error as exc:
            raise PublicationLeft(str(exc).strip()) from exc


def sql_by_hand(source: Source, slot: SlotName) -> str:
    """What a person runs to remove the slot. The name holds only a-z, 0-9 and _."""
    where = " ".join(f"{source.database_name} on {source.host}".split())  # one line: it is a comment
    lines = [
        f"-- connect to database {where}",
        f"SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '{slot.name}';",
    ]
    if slot.has_publication:
        lines.append(f"DROP PUBLICATION IF EXISTS {slot.name};")
    return "\n".join(lines)
