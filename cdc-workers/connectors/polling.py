"""
P2.12 — Polling Connector (cursor-based fallback).

Used when binlog/WAL/change-streams are unavailable.
Polls each table on a configurable interval using a monotonically increasing
cursor column (e.g. updated_at or auto-increment id).

Also detects deletes (spec §2 PDF2):
  Every delete_check_interval_seconds the connector reads the keys of the whole
  table. Keys it knew before and no longer finds are emitted as deletes (op='d').
  The known keys are held in memory, so rows deleted while the worker is down
  are not noticed.
"""

from __future__ import annotations

import asyncio
import logging
import time
from typing import AsyncIterator, Optional

from connectors.base import BaseConnector
from cdc_worker.event_envelope import CDCEvent, build_event

log = logging.getLogger(__name__)


def _key(row: dict, pk_cols: list) -> tuple:
    values = (row.get(col) for col in pk_cols)
    return tuple(bytes(v) if isinstance(v, (bytearray, memoryview)) else v for v in values)


class PollingConnector(BaseConnector):
    """
    Polls a relational database for new/updated rows.

    source config keys:
        source_id, bank_id, tenant_id, host, port, database_name,
        username, password, connector_type (mysql or postgresql),
        poll_interval_seconds (default 30),
        delete_check_interval_seconds (default 300),
        assigned_tables: [
            {
                "schema_name": ...,
                "table_name": ...,
                "cursor_column": "updated_at",  # or "id"
                "pk_columns": ["id"]
            }
        ]
    """

    def __init__(self, source: dict, checkpoint_manager) -> None:
        super().__init__(source, checkpoint_manager)
        self._running = False
        self._known_keys: dict = {}      # (schema, table) → set of key tuples
        self._next_key_read: dict = {}   # (schema, table) → time of the next read of all keys

    async def stream_events(self) -> AsyncIterator[CDCEvent]:
        source = self._source
        source_id = source["source_id"]
        bank_id = source["bank_id"]
        tenant_id = source["tenant_id"]
        interval = source.get("poll_interval_seconds", 30)
        delete_interval = source.get("delete_check_interval_seconds", 300)

        conn = self._connect()
        self._running = True

        try:
            while self._running:
                for table_cfg in source.get("assigned_tables", []):
                    schema = table_cfg["schema_name"]
                    table = table_cfg["table_name"]
                    cursor_col = table_cfg.get("cursor_column", "updated_at")
                    pk_cols = table_cfg.get("pk_columns", ["id"])

                    # The worker writes its own values under (schema, table).
                    cursor_key = ("__poll__", f"{schema}.{table}")
                    last_cursor = self._ckpt.get(source_id, *cursor_key) or "0"

                    rows = self._fetch_new_rows(conn, schema, table, cursor_col, last_cursor)
                    known = self._known_keys.get((schema, table))

                    # --- upsert events (insert / update) ---
                    for row in rows:
                        if not self._running:
                            break
                        pk_values = {col: row.get(col) for col in pk_cols}
                        if known is not None:
                            known.add(_key(row, pk_cols))
                        new_cursor = str(row.get(cursor_col, last_cursor))
                        lsn = f"poll:{schema}.{table}:{new_cursor}"
                        ts_ms = int(time.time() * 1000)

                        event = build_event(
                            op="c",  # polling can't distinguish insert from update
                            source_id=source_id, bank_id=bank_id, tenant_id=tenant_id,
                            schema_name=schema, table_name=table,
                            lsn=lsn, ts_ms=ts_ms, pk_values=pk_values,
                            before=None, after=row,
                        )
                        yield event
                        last_cursor = new_cursor

                    if rows:
                        self.flush()
                        self._ckpt.set(source_id, *cursor_key, last_cursor)

                    # --- deletes: keys that a read of the whole table no longer finds ---
                    if time.monotonic() < self._next_key_read.get((schema, table), 0.0):
                        continue
                    present = self._fetch_keys(conn, schema, table, pk_cols)
                    for key in (known or set()) - present:
                        pk_values = dict(zip(pk_cols, key))
                        now = time.time()
                        yield build_event(
                            op="d",
                            source_id=source_id, bank_id=bank_id, tenant_id=tenant_id,
                            schema_name=schema, table_name=table,
                            lsn=f"poll-delete:{schema}.{table}:{int(now)}", ts_ms=int(now * 1000),
                            pk_values=pk_values, before=pk_values, after=None,
                        )
                    self._known_keys[(schema, table)] = present
                    self._next_key_read[(schema, table)] = time.monotonic() + delete_interval

                self.flush()
                await asyncio.sleep(interval)

        except asyncio.CancelledError:
            raise
        finally:
            try:
                conn.close()
            except Exception:
                pass

    # ------------------------------------------------------------------
    # DB helpers (connector-type aware)
    # ------------------------------------------------------------------

    def _connect(self):
        connector_type = self._source.get("connector_type", "mysql").lower()
        host = self._source["host"]
        port = self._source.get("port")
        db = self._source["database_name"]
        user = self._source["username"]
        pw = self._source["password"]

        if connector_type == "postgresql":
            import psycopg2
            import psycopg2.extras
            port = port or 5432
            conn = psycopg2.connect(
                host=host, port=port, dbname=db, user=user, password=pw,
                connect_timeout=5,
            )
            conn.autocommit = True
            return conn
        else:
            import pymysql
            import pymysql.cursors
            port = port or 3306
            return pymysql.connect(
                host=host, port=port, database=db, user=user, password=pw,
                connect_timeout=5,
                cursorclass=pymysql.cursors.DictCursor,
                autocommit=True,  # otherwise every poll sees the data of the first one
            )

    def _quoted(self, name: str) -> str:
        mark = '"' if self._source.get("connector_type", "mysql").lower() == "postgresql" else "`"
        return mark + name.replace(mark, mark * 2) + mark

    def _fetch_keys(self, conn, schema: str, table: str, pk_cols: list) -> set:
        """Read the key of every row of the table."""
        columns = ", ".join(self._quoted(col) for col in pk_cols)
        with conn.cursor() as cur:
            cur.execute(f"SELECT {columns} FROM {self._quoted(schema)}.{self._quoted(table)}")
            rows = cur.fetchall()
        return {_key(row if isinstance(row, dict) else dict(zip(pk_cols, row)), pk_cols) for row in rows}

    def _fetch_new_rows(self, conn, schema: str, table: str, cursor_col: str, last_cursor: str):
        connector_type = self._source.get("connector_type", "mysql").lower()
        full_table = f"{self._quoted(schema)}.{self._quoted(table)}"
        cursor_name = self._quoted(cursor_col)
        sql = f"SELECT * FROM {full_table} WHERE {cursor_name} > %s ORDER BY {cursor_name} LIMIT 1000"
        if connector_type == "postgresql":
            import psycopg2.extras
            with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
                cur.execute(sql, (last_cursor,))
                return [dict(row) for row in cur.fetchall()]
        else:
            with conn.cursor() as cur:
                cur.execute(sql, (last_cursor,))
                return cur.fetchall()
