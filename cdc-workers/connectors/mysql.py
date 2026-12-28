"""
P2.9 — MySQL Connector (binlog ROW format).

Reads from MySQL replication stream using python-mysql-replication.
Resumes from the last committed (log_file, log_pos) stored in SQLite.
Emits only tables in the assigned table list.

Prerequisites on the MySQL server:
  binlog_format = ROW
  GRANT REPLICATION SLAVE, SELECT ON *.* TO 'cdc_user'@'%';

server_id is derived from the source UUID to ensure uniqueness across workers.
"""

from __future__ import annotations

import asyncio
import hashlib
import logging
import threading
import time
from contextlib import contextmanager
from typing import AsyncIterator, Optional, Tuple

from connectors.base import BaseConnector
from connectors.ssh_login import known_host_key, login
from cdc_worker.event_envelope import CDCEvent, build_event

log = logging.getLogger(__name__)


def _sanitize_scalar(v):
    """Decode a bytes value to str so it survives json.dumps downstream.

    python-mysql-replication can hand back raw bytes for BLOB/BINARY/JSON
    columns (and, for tables whose TABLE_MAP_EVENT lacks full metadata,
    occasionally for the column name itself). event_envelope.to_redis_dict()
    JSON-encodes every row unconditionally, and json.dumps refuses non-str
    dict keys outright (default= only rescues values) — one such row used to
    crash the entire per-source streaming task with no retry (see
    worker._run_source), permanently killing CDC for that source until the
    pod restarted.
    """
    if isinstance(v, bytes):
        try:
            return v.decode("utf-8")
        except UnicodeDecodeError:
            return v.hex()
    if isinstance(v, dict):
        return _sanitize_row(v)
    if isinstance(v, (list, tuple, set)):
        return [_sanitize_scalar(x) for x in v]
    return v


def _sanitize_row(row: dict) -> dict:
    """Recursively coerce bytes keys/values in a binlog row dict to str."""
    return {_sanitize_scalar(k): _sanitize_scalar(v) for k, v in row.items()}


@contextmanager
def _ssh_tunnel_ctx(ssh_config: dict, target_host: str, target_port: int):
    """
    Context manager that creates an SSH tunnel when ssh_config is provided.
    Yields (local_host, local_port) — either the tunnel endpoint or
    the original (target_host, target_port) if no tunnel is needed.
    """
    if not ssh_config or not ssh_config.get("tunnel_host"):
        yield target_host, target_port
        return

    from sshtunnel import SSHTunnelForwarder

    how = login(ssh_config)
    server = SSHTunnelForwarder(
        (ssh_config["tunnel_host"], int(ssh_config.get("tunnel_port") or 22)),
        remote_bind_address=(target_host, target_port),
        ssh_username=ssh_config.get("tunnel_username", ""),
        ssh_pkey=how.get("pkey"), ssh_password=how.get("password"),
        ssh_host_key=known_host_key(ssh_config), set_keepalive=15,
        ssh_config_file=None, allow_agent=False, host_pkey_directories=[],
    )
    server.start()
    log.info("SSH tunnel established: localhost:%d -> %s:%d (via %s)",
             server.local_bind_port, target_host, target_port, ssh_config["tunnel_host"])
    try:
        yield "127.0.0.1", server.local_bind_port
    finally:
        server.stop()
        log.info("SSH tunnel closed")


def _server_id_from_uuid(source_id: str) -> int:
    """Deterministic server_id from source UUID (fits in MySQL's 32-bit range)."""
    return int(hashlib.md5(source_id.encode()).hexdigest(), 16) % (2 ** 32)


class MySQLConnector(BaseConnector):
    """
    Streams CDC events from a MySQL binlog.

    source config keys:
        source_id, bank_id, tenant_id, host, port, database_name,
        username, password (plaintext, already decrypted),
        assigned_tables: [{"schema_name": ..., "table_name": ...}, ...]
    """

    def __init__(self, source: dict, checkpoint_manager) -> None:
        super().__init__(source, checkpoint_manager)
        self._stream = None
        self._running = False
        self._col_names: dict = {}  # (schema, table) -> [col_name, ...]
        self._pk_cols: dict  = {}  # (schema, table) -> [pk_col_name, ...]

    def _fetch_column_names(self, connection_settings: dict, ssh_config: dict = None) -> None:
        """Query INFORMATION_SCHEMA to get ordered column names for all tables."""
        import pymysql
        ssh_config = ssh_config or {}
        orig_host = connection_settings["host"]
        orig_port = connection_settings["port"]
        with _ssh_tunnel_ctx(ssh_config, orig_host, orig_port) as (tunnel_host, tunnel_port):
            conn = pymysql.connect(
                host=tunnel_host,
                port=tunnel_port,
                user=connection_settings["user"],
                password=connection_settings["passwd"],
            )
            try:
                with conn.cursor() as cur:
                    cur.execute("""
                        SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, ORDINAL_POSITION
                        FROM INFORMATION_SCHEMA.COLUMNS
                        ORDER BY TABLE_SCHEMA, TABLE_NAME, ORDINAL_POSITION
                    """)
                    for schema, table, col, pos in cur.fetchall():
                        key = (schema, table)
                        if key not in self._col_names:
                            self._col_names[key] = []
                        self._col_names[key].append(col)
                    # Load primary key columns
                    cur.execute("""
                        SELECT k.TABLE_SCHEMA, k.TABLE_NAME, k.COLUMN_NAME
                        FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE k
                        JOIN INFORMATION_SCHEMA.TABLE_CONSTRAINTS tc
                          ON tc.CONSTRAINT_SCHEMA = k.CONSTRAINT_SCHEMA
                         AND tc.TABLE_NAME = k.TABLE_NAME
                         AND tc.CONSTRAINT_NAME = k.CONSTRAINT_NAME
                        WHERE tc.CONSTRAINT_TYPE = 'PRIMARY KEY'
                        ORDER BY k.TABLE_SCHEMA, k.TABLE_NAME, k.ORDINAL_POSITION
                    """)
                    for schema, table, col in cur.fetchall():
                        key = (schema, table)
                        if key not in self._pk_cols:
                            self._pk_cols[key] = []
                        self._pk_cols[key].append(col)
            finally:
                conn.close()
        log.info("Loaded column names for %d tables, PK info for %d tables from INFORMATION_SCHEMA",
                 len(self._col_names), len(self._pk_cols))

    def _remap_row(self, schema: str, table: str, row: dict) -> dict:
        """Replace UNKNOWN_COLn keys with real column names if available."""
        col_list = self._col_names.get((schema, table))
        if col_list and any(
            isinstance(k, str) and k.startswith("UNKNOWN_COL") for k in row
        ):
            row = {col_list[i]: v for i, v in enumerate(row.values()) if i < len(col_list)}
        return _sanitize_row(row)

    # ------------------------------------------------------------------
    # stream_events
    # ------------------------------------------------------------------

    async def stream_events(self) -> AsyncIterator[CDCEvent]:
        from pymysqlreplication import BinLogStreamReader
        from pymysqlreplication.row_event import (
            WriteRowsEvent,
            UpdateRowsEvent,
            DeleteRowsEvent,
        )
        from pymysqlreplication.event import QueryEvent, HeartbeatLogEvent

        source = self._source
        source_id = source["source_id"]
        bank_id = source["bank_id"]
        tenant_id = source["tenant_id"]
        ssh_config = source.get("ssh_config") or {}

        assigned_tables = {
            (t["schema_name"], t["table_name"])
            for t in source.get("assigned_tables", [])
        }

        # Resume position
        log_file, log_pos = self._get_resume_position(source_id, assigned_tables)

        orig_host = source["host"]
        orig_port = source.get("port", 3306)

        # Spec §5 (P5-10): TLS cert validation — pass ssl config when provided
        ssl_opts = {}
        if source.get("ssl_ca"):
            ssl_opts["ssl_ca"] = source["ssl_ca"]
        if source.get("ssl_cert"):
            ssl_opts["ssl_cert"] = source["ssl_cert"]
        if source.get("ssl_key"):
            ssl_opts["ssl_key"] = source["ssl_key"]

        with _ssh_tunnel_ctx(ssh_config, orig_host, orig_port) as (eff_host, eff_port):
            connection_settings = {
                "host": eff_host,
                "port": eff_port,
                "user": source["username"],
                "passwd": source["password"],
            }
            if ssl_opts:
                ssl_opts["ssl_verify_cert"] = source.get("ssl_verify", True)
                connection_settings["ssl"] = ssl_opts

            # Fetch real column names so UNKNOWN_COLn keys get replaced
            # (pass ssh_config=None since the tunnel is already established via eff_host/eff_port)
            try:
                self._fetch_column_names(connection_settings)
            except Exception as exc:
                log.warning("Could not fetch column names (will use raw keys): %s", exc)
            server_id = _server_id_from_uuid(source_id)

            kwargs = dict(
                connection_settings=connection_settings,
                server_id=server_id,
                only_events=[WriteRowsEvent, UpdateRowsEvent, DeleteRowsEvent, QueryEvent, HeartbeatLogEvent],
                resume_stream=True,
                # Bug found via live testing: blocking=False makes
                # BinLogStreamReader do a single non-blocking pass over
                # whatever is already buffered, then its internal generator
                # is exhausted. The surrounding `while self._running: for
                # binlog_event in self._stream:` loop re-enters the SAME
                # now-exhausted iterator forever — Python iterators don't
                # reset themselves — so it never actually re-polls MySQL for
                # new binlog data again. Net effect: the connector reports
                # "streaming" and never errors (there's nothing to catch —
                # it isn't failing, it's just permanently done), but zero
                # events are ever produced after the first pass, no matter
                # how much new data the source writes. Confirmed live: the
                # `cdc_events_total` counter never incremented once across a
                # 20+ hour pod lifetime. blocking=True makes the reader
                # actually block waiting for the next binlog event, which is
                # the correct behavior for a continuous CDC daemon.
                blocking=True,
                # Bug #23 (found live, this test run): pymysqlreplication's
                # RowsEvent._read_string() decodes every string/text column
                # with errors="strict" by default. Confirmed live against
                # this table's real, pre-existing data (row count matched
                # the clean baseline — not test-batch debris): one or more
                # historical rows contain bytes that aren't valid UTF-8 in a
                # varchar/text column despite the table's declared utf8mb4
                # charset (a common real-world mismatch — e.g. a row
                # inserted under a different client charset at some point).
                # This crashed the ENTIRE binlog stream every retry, always
                # on the same row (the checkpoint position doesn't move past
                # a crash), permanently blocking CDC for this source.
                # ignore_decode_errors=True is pymysqlreplication's own
                # supported knob for exactly this (decode_errors="ignore"
                # instead of "strict") — skips the bad bytes in that one
                # field rather than crashing the whole stream.
                ignore_decode_errors=True,
            )
            if log_file and log_pos:
                kwargs["log_file"] = log_file
                kwargs["log_pos"] = log_pos

            # Use BinLogStreamReader's built-in server-side filters for efficiency
            if assigned_tables:
                schemas = list({s for s, _ in assigned_tables})
                tables = list({t for _, t in assigned_tables})
                kwargs["only_schemas"] = schemas
                kwargs["only_tables"] = tables

            self._stream = BinLogStreamReader(**kwargs)
            self._running = True

            # Perf fix: BinLogStreamReader is a plain SYNCHRONOUS, blocking
            # iterator (its `blocking=True` read is a raw socket recv, not
            # asyncio-aware). Iterating it directly with a bare `for` inside
            # this `async def` — as the previous code did — freezes the
            # ENTIRE event loop for as long as that read blocks. worker.py
            # runs every source's stream_events() concurrently via
            # asyncio.gather (bounded by MAX_CONCURRENT_TABLES), all sharing
            # ONE event loop — so one source's blocking binlog read stalls
            # every other source/table's processing, checkpoint syncs, and
            # heartbeats too. Confirmed live: CDC throughput/pickup latency
            # degrades sharply once more than one table is actively
            # streaming, exactly matching the reported "binlog reads are
            # slow after initial sync" symptom.
            #
            # Fix: run the blocking iteration in a dedicated background
            # thread that hands events to this coroutine via an
            # asyncio.Queue (thread → loop handoff via
            # call_soon_threadsafe). The async side just awaits the queue,
            # which never blocks the event loop — other concurrent sources
            # keep making progress, and this source picks up each new event
            # immediately (no more polling sleep either).
            loop = asyncio.get_event_loop()
            event_queue: asyncio.Queue = asyncio.Queue(maxsize=50000)
            _STOP = object()

            def _put_blocking(item) -> None:
                # 2026-08-28 fix: call_soon_threadsafe(put_nowait, ...) never
                # blocks the reader thread, so a burst that outruns the async
                # consumer (confirmed live: a 30M-row single-transaction
                # LOAD DATA commit) fills this queue and every subsequent
                # put_nowait raises QueueFull as an unhandled exception in
                # the loop callback -- the binlog event is silently dropped,
                # not retried. asyncio.run_coroutine_threadsafe(queue.put(...))
                # schedules the real (awaiting) Queue.put coroutine on the
                # loop and .result() blocks THIS thread until it completes,
                # so the reader naturally pauses (backpressure) instead of
                # losing events when the consumer falls behind.
                asyncio.run_coroutine_threadsafe(event_queue.put(item), loop).result()

            def _reader_thread() -> None:
                try:
                    for binlog_event in self._stream:
                        if not self._running:
                            break
                        _put_blocking(binlog_event)
                except Exception as exc:  # surfaced on the async side below
                    _put_blocking(exc)
                finally:
                    _put_blocking(_STOP)

            reader_thread = threading.Thread(
                target=_reader_thread, name=f"mysql-binlog-{source_id}", daemon=True
            )
            reader_thread.start()

            try:
                while self._running:
                    binlog_event = await event_queue.get()

                    if binlog_event is _STOP:
                        break
                    if isinstance(binlog_event, Exception):
                        raise binlog_event

                    if isinstance(binlog_event, HeartbeatLogEvent):
                        log.debug("MySQL heartbeat received — stream alive at %s",
                                  getattr(binlog_event, "log_pos", "?"))
                        continue

                    if isinstance(binlog_event, QueryEvent):
                        query = getattr(binlog_event, "query", "") or ""
                        log.info("DDL event in binlog: %s", query)
                        if any(kw in query.upper() for kw in ("ALTER", "CREATE", "DROP", "RENAME")):
                            await self._notify_ddl_change(
                                source_id=source_id,
                                schema_name=getattr(binlog_event, "schema", source.get("database_name", "")),
                                table_name="",
                                ddl_query=query,
                            )
                        continue

                    schema = binlog_event.schema
                    table = binlog_event.table
                    if assigned_tables and (schema, table) not in assigned_tables:
                        continue

                    lsn = f"{self._stream.log_file}:{self._stream.log_pos}"
                    ts_ms = (binlog_event.timestamp or int(time.time())) * 1000

                    for row in binlog_event.rows:
                        if isinstance(binlog_event, WriteRowsEvent):
                            after = self._remap_row(schema, table, row["values"])
                            pk = self._extract_pk(binlog_event, after)
                            event = build_event(
                                op="c", source_id=source_id, bank_id=bank_id,
                                tenant_id=tenant_id, schema_name=schema, table_name=table,
                                lsn=lsn, ts_ms=ts_ms, pk_values=pk,
                                before=None, after=after,
                            )
                        elif isinstance(binlog_event, UpdateRowsEvent):
                            before = self._remap_row(schema, table, row["before_values"])
                            after = self._remap_row(schema, table, row["after_values"])
                            pk = self._extract_pk(binlog_event, after)
                            event = build_event(
                                op="u", source_id=source_id, bank_id=bank_id,
                                tenant_id=tenant_id, schema_name=schema, table_name=table,
                                lsn=lsn, ts_ms=ts_ms, pk_values=pk,
                                before=before, after=after,
                            )
                        else:  # DeleteRowsEvent
                            before = self._remap_row(schema, table, row["values"])
                            pk = self._extract_pk(binlog_event, before)
                            event = build_event(
                                op="d", source_id=source_id, bank_id=bank_id,
                                tenant_id=tenant_id, schema_name=schema, table_name=table,
                                lsn=lsn, ts_ms=ts_ms, pk_values=pk,
                                before=before, after=None,
                            )

                        yield event

            except asyncio.CancelledError:
                raise
            finally:
                # self.close() closes the underlying socket first — that's
                # what actually unblocks the reader thread's blocking recv()
                # if it's mid-read. Joining before closing would just wait
                # out the full timeout for nothing.
                self._running = False
                await self.close()
                reader_thread.join(timeout=5)

    # ------------------------------------------------------------------
    # Helpers
    # ------------------------------------------------------------------

    def _get_resume_position(self, source_id: str, assigned_tables: set):
        """Return (log_file, log_pos) to resume streaming from, or (None, None)
        if no checkpoint exists yet (first-ever start for this source).

        Bug found live: this used to read a fixed pseudo-key
        `.get(source_id, "__binlog__", "__position__")` that is NEVER
        written anywhere in this codebase — worker.py only ever calls
        `self._local_ckpt.set(source_id, event.schema_name, event.table_name,
        event.lsn)`, i.e. checkpoints are stored PER TABLE, not under that
        special key. So this always returned (None, None), meaning every
        worker restart (crash, redeploy, OOM) made BinLogStreamReader start
        from the CURRENT binlog tip instead of the last processed position
        — silently skipping every event written between the last real
        checkpoint and the restart. No error, no warning: just permanent,
        silent data loss on every restart.

        Fix: MySQL's binlog is one global stream shared by all tables, but
        checkpoints are tracked per (schema, table) since events for
        different tables interleave in it. Resuming correctly means taking
        the EARLIEST (minimum) position across all of this source's
        assigned tables' checkpoints — some tables' events may be
        re-delivered (fine: downstream apply is PK-based upsert/delete,
        idempotent), but none are skipped.
        """
        all_checkpoints = self._ckpt.get_all_for_source(source_id)
        if assigned_tables:
            all_checkpoints = {
                k: v for k, v in all_checkpoints.items() if k in assigned_tables
            }
        if not all_checkpoints:
            return None, None

        def _sort_key(lsn: str):
            log_file, _, pos = lsn.rpartition(":")
            return (log_file, int(pos))

        earliest = min(all_checkpoints.values(), key=_sort_key)
        log_file, _, log_pos = earliest.rpartition(":")
        return log_file, int(log_pos)

    async def _notify_ddl_change(
        self, source_id: str, schema_name: str, table_name: str, ddl_query: str
    ) -> None:
        """Report a DDL change to the control plane for schema re-introspection.
        Spec §1: 'Handles DDL events by sending schema change notifications to the control plane.'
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
                        "ddl_query": ddl_query,
                        "change_type": "ddl_detected",
                    },
                    headers={"X-Worker-Token": settings.WORKER_TOKEN},
                    timeout=5.0,
                )
            log.info("DDL change reported to control plane for source=%s", source_id)
        except Exception as exc:
            log.warning("Could not report DDL change to control plane: %s", exc)

    def _extract_pk(self, event, row: dict) -> dict:
        """Extract primary key columns from the row using INFORMATION_SCHEMA PK data."""
        schema = getattr(event, 'schema', None) or getattr(event, 'table_map', {}).get(event.table, None)
        # Use INFORMATION_SCHEMA-loaded PK columns (most reliable)
        table_name = event.table
        schema_name = getattr(event, 'schema', None)
        if schema_name:
            pk_cols = self._pk_cols.get((schema_name, table_name))
            if pk_cols:
                result = {col: row.get(col) for col in pk_cols if col in row}
                if result:
                    return result
        # Fallback: try pymysqlreplication primary_key attribute (string names only)
        raw_pk = getattr(event.table_map.get(event.table, None), "primary_key", None)
        if raw_pk:
            str_pk = [c for c in raw_pk if isinstance(c, str) and c in row]
            if str_pk:
                return {col: row.get(col) for col in str_pk}
        # Final fallback: look for a column named 'id'
        if 'id' in row:
            return {'id': row['id']}
        return {}

    async def close(self) -> None:
        self._running = False
        if self._stream:
            self._stream.close()
            self._stream = None
