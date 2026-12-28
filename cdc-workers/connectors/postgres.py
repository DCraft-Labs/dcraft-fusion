"""
P2.10 — PostgreSQL Logical Replication Connector.

Uses psycopg2 LogicalReplicationConnection with the wal2json plugin.

CRITICAL: send_feedback() must be called every ≤10 seconds even when idle.
Without this, WAL accumulates and can crash the source database.

A position is saved and confirmed only after self.flush() has stored the events.

Slot name: fusion_{source_id_alphanum[:20]}
The slot is kept on shutdown. The control plane drops it when no connection uses the source.
"""

from __future__ import annotations

import asyncio
import json
import logging
import re
import time
from typing import AsyncIterator, Optional

from connectors.base import BaseConnector
from cdc_worker.event_envelope import CDCEvent, build_event

log = logging.getLogger(__name__)

FEEDBACK_INTERVAL = 10  # seconds — DO NOT increase
STORE_INTERVAL = 0.5  # seconds between saved positions while changes keep coming
POSITION_KEY = ("__wal__", "__lsn__")
DROPPED_KEY = ("__wal__", "__slot_dropped__")


def _parse_lsn(value: Optional[str]) -> Optional[int]:
    """Read a position written as "16/B374D848" or as a whole number."""
    if not value:
        return None
    if "/" in value:
        high, low = value.split("/")
        return (int(high, 16) << 32) | int(low, 16)
    return int(value)


def _slot_name(source_id: str) -> str:
    # The control plane drops the slot by this name: see slots_of in capture_server.py there.
    alphanum = re.sub(r"[^a-z0-9]", "", source_id.lower())
    return f"fusion_{alphanum[:20]}"


class PostgresConnector(BaseConnector):
    """
    Streams CDC events via PostgreSQL logical replication (wal2json).

    source config keys:
        source_id, bank_id, tenant_id, host, port, database_name,
        username, password (plaintext, already decrypted),
        assigned_tables: [{"schema_name": ..., "table_name": ...}]
    """

    def __init__(self, source: dict, checkpoint_manager) -> None:
        super().__init__(source, checkpoint_manager)
        self._conn: Optional[object] = None
        self._cursor: Optional[object] = None
        self._running = False
        self._last_feedback = 0.0

    # ------------------------------------------------------------------
    # stream_events
    # ------------------------------------------------------------------

    async def stream_events(self) -> AsyncIterator[CDCEvent]:
        import psycopg2
        from psycopg2.extras import LogicalReplicationConnection

        source = self._source
        source_id = source["source_id"]
        bank_id = source["bank_id"]
        tenant_id = source["tenant_id"]
        slot = _slot_name(source_id)

        dsn = (
            f"host={source['host']} port={source.get('port', 5432)} "
            f"dbname={source['database_name']} user={source['username']} "
            f"password={source['password']}"
        )
        # Spec §5 (P5-10): TLS cert validation
        if source.get("ssl_ca") or source.get("sslmode"):
            sslmode = source.get("sslmode", "verify-full")
            dsn += f" sslmode={sslmode}"
            if source.get("ssl_ca"):
                dsn += f" sslrootcert={source['ssl_ca']}"
            if source.get("ssl_cert"):
                dsn += f" sslcert={source['ssl_cert']}"
            if source.get("ssl_key"):
                dsn += f" sslkey={source['ssl_key']}"

        self._conn = psycopg2.connect(dsn, connection_factory=LogicalReplicationConnection)
        self._cursor = self._conn.cursor()
        self._running = True
        self._last_feedback = time.monotonic()
        last_stored = time.monotonic()
        confirmed = 0  # the last position given to psycopg2
        unstored: Optional[int] = None  # end of the last transaction read but not stored
        # Track known columns per table to detect schema changes mid-stream
        _known_columns: dict[str, set] = {}

        try:
            start = self._prepare_slot(dsn, slot)

            options = {
                "pretty-print": "0",
                "include-lsn": "1",
                "include-timestamp": "1",
            }
            self._cursor.start_replication(
                slot_name=slot,
                decode=True,
                start_lsn=start,
                options=options,
            )

            while self._running:
                msg = self._cursor.read_message()

                if msg is not None:
                    payload = json.loads(msg.payload)
                    # data_start is where the transaction began; "nextlsn" is where it ended.
                    # The beginning is safe too: the transaction is then only sent again.
                    end = _parse_lsn(payload.get("nextlsn")) or msg.data_start

                    for change in payload.get("change", []):
                        self._keep_alive()
                        # Schema-mismatch detection: if new columns appear that were
                        # not seen before, notify the control plane.
                        # Spec §1: "Detects DDL messages and notifies the control plane."
                        schema_key = f"{change.get('schema', 'public')}.{change.get('table', '')}"
                        col_names = set(change.get("columnnames", []))
                        if col_names and schema_key in _known_columns:
                            new_cols = col_names - _known_columns[schema_key]
                            if new_cols:
                                await self._notify_schema_mismatch(
                                    source_id=source_id,
                                    schema_name=change.get("schema", "public"),
                                    table_name=change.get("table", ""),
                                    new_columns=sorted(new_cols),
                                )
                        # An update leaves out large unchanged columns, so only ever add.
                        _known_columns.setdefault(schema_key, set()).update(col_names)

                        event = self._parse_change(change, str(end), source_id, bank_id, tenant_id)
                        if event:
                            yield event

                    unstored = end

                # psycopg2 confirms everything it has seen once the confirmed position passes
                # the start of the last message. A transaction that began before that position
                # must therefore be stored before the next read.
                if unstored is not None and (
                    msg is None
                    or msg.data_start <= confirmed
                    or time.monotonic() - last_stored >= STORE_INTERVAL
                ):
                    self.flush()  # returns only when the events are in Redis or on disk
                    self._ckpt.set(source_id, POSITION_KEY[0], POSITION_KEY[1], str(unstored))
                    self._cursor.send_feedback(flush_lsn=unstored)
                    confirmed = max(confirmed, unstored)
                    unstored = None
                    last_stored = time.monotonic()

                self._keep_alive()
                if msg is None:
                    await asyncio.sleep(0.05)

        except asyncio.CancelledError:
            raise
        finally:
            await self.close()

    def _keep_alive(self) -> None:
        """Repeat the confirmed position in time, also inside a very large transaction."""
        now = time.monotonic()
        if now - self._last_feedback >= FEEDBACK_INTERVAL:
            self._cursor.send_feedback(force=True)
            self._last_feedback = now

    # ------------------------------------------------------------------
    # Slot
    # ------------------------------------------------------------------

    def _prepare_slot(self, dsn: str, slot: str) -> int:
        """Find or create the slot and return the position to start from (0 = the slot's own)."""
        import psycopg2
        from cdc_worker.config import settings

        source_id = self._source["source_id"]
        saved = _parse_lsn(self._ckpt.get(source_id, *POSITION_KEY))

        conn = psycopg2.connect(dsn)
        try:
            with conn.cursor() as cur:
                cur.execute("SELECT 1 FROM pg_replication_slots WHERE slot_name = %s", (slot,))
                exists = cur.fetchone() is not None
                cur.execute(
                    "SELECT CASE WHEN pg_is_in_recovery() THEN NULL "
                    "ELSE pg_current_wal_flush_lsn() - '0/0'::pg_lsn END"
                )
                log_end = cur.fetchone()[0]
                self._warn_about_identity(cur)
        finally:
            conn.close()

        if exists:
            if saved and log_end is not None and saved > log_end:
                raise RuntimeError(
                    f"source {source_id}: the saved log position is past the end of the server's log. "
                    "The server was restored or replaced, so the tables must be loaded again."
                )
            log.info("Replication slot %s already exists — resuming", slot)
            return saved or 0

        # Dropped by the control plane while no connection used the source: begin like a new one.
        dropped_at = self._source.get("dropped_slots", {}).get(slot)
        new_start = dropped_at is not None and dropped_at != self._ckpt.get(source_id, *DROPPED_KEY)
        if saved and not new_start and not settings.CDC_START_AT_END:
            raise RuntimeError(
                f"source {source_id}: replication slot {slot} is gone, so changes since the saved position "
                "are lost. Load the tables again, then set CDC_START_AT_END=1 for one start."
            )
        self._cursor.create_replication_slot(slot, output_plugin="wal2json")
        if dropped_at is not None:
            self._ckpt.set(source_id, *DROPPED_KEY, dropped_at)
        log.warning("Created replication slot %s; changes made before now are not in it", slot)
        return 0

    def _warn_about_identity(self, cur) -> None:
        for assigned in self._source.get("assigned_tables", []):
            schema, table = assigned["schema_name"], assigned["table_name"]
            cur.execute(
                "SELECT c.relreplident FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace "
                "WHERE n.nspname = %s AND c.relname = %s",
                (schema, table),
            )
            row = cur.fetchone()
            if row and row[0] != "f":
                log.warning(
                    "%s.%s does not have REPLICA IDENTITY FULL: updates can miss large unchanged columns, "
                    "and without a primary key updates and deletes are not sent at all", schema, table,
                )

    # ------------------------------------------------------------------
    # Parsing
    # ------------------------------------------------------------------

    @staticmethod
    def _parse_change(
        change: dict, lsn: str, source_id: str, bank_id: str, tenant_id: str
    ) -> Optional[CDCEvent]:
        kind = change.get("kind", "")
        schema = change.get("schema", "public")
        table = change.get("table", "")
        ts_ms = int(time.time() * 1000)

        if kind == "insert":
            after = dict(zip(change.get("columnnames", []), change.get("columnvalues", [])))
            pk = {k: v for k, v in after.items() if k in change.get("keynames", [])} or after
            return build_event(
                op="c", source_id=source_id, bank_id=bank_id, tenant_id=tenant_id,
                schema_name=schema, table_name=table, lsn=lsn, ts_ms=ts_ms,
                pk_values=pk, before=None, after=after,
            )
        elif kind == "update":
            after = dict(zip(change.get("columnnames", []), change.get("columnvalues", [])))
            before_vals = change.get("oldkeys", {})
            before = (
                dict(zip(before_vals.get("keynames", []), before_vals.get("keyvalues", [])))
                if before_vals else None
            )
            # wal2json leaves out large columns that did not change; take them from the old row.
            for column, value in (before or {}).items():
                after.setdefault(column, value)
            pk = {k: v for k, v in after.items() if k in before_vals.get("keynames", [])} or after
            return build_event(
                op="u", source_id=source_id, bank_id=bank_id, tenant_id=tenant_id,
                schema_name=schema, table_name=table, lsn=lsn, ts_ms=ts_ms,
                pk_values=pk, before=before, after=after,
            )
        elif kind == "delete":
            before_vals = change.get("oldkeys", {})
            before = dict(zip(before_vals.get("keynames", []), before_vals.get("keyvalues", [])))
            pk = before
            return build_event(
                op="d", source_id=source_id, bank_id=bank_id, tenant_id=tenant_id,
                schema_name=schema, table_name=table, lsn=lsn, ts_ms=ts_ms,
                pk_values=pk, before=before, after=None,
            )
        return None

    # ------------------------------------------------------------------
    # Schema-mismatch notification
    # ------------------------------------------------------------------

    async def _notify_schema_mismatch(
        self, source_id: str, schema_name: str, table_name: str, new_columns: list
    ) -> None:
        """
        Report newly-appearing columns to the control plane so schema evolution
        can be applied.
        Spec §1 (Postgres): 'Detects DDL messages and notifies the control plane
        to trigger schema re-introspection.'
        """
        try:
            import httpx
            from cdc_worker.config import settings
            async with httpx.AsyncClient() as client:
                await client.post(
                    f"{settings.CONTROL_PLANE_URL}/api/v1/internal/report-ddl-change",
                    json={
                        "source_id": source_id,
                        "schema_name": schema_name,
                        "table_name": table_name,
                        "ddl_query": f"ALTER TABLE {schema_name}.{table_name} ADD COLUMN {', '.join(new_columns)}",
                        "change_type": "column_added",
                    },
                    headers={"X-Worker-Token": settings.WORKER_TOKEN},
                    timeout=5.0,
                )
            log.info(
                "Schema mismatch reported: new columns %s in %s.%s",
                new_columns, schema_name, table_name,
            )
        except Exception as exc:
            log.warning("Could not report schema mismatch to control plane: %s", exc)

    # ------------------------------------------------------------------
    # Cleanup
    # ------------------------------------------------------------------

    async def close(self) -> None:
        """Close the connection. The slot stays: it holds the changes made until the next start."""
        self._running = False
        if self._cursor:
            self._cursor.close()
            self._cursor = None
        if self._conn:
            self._conn.close()
            self._conn = None
