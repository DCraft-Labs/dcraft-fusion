"""
Transform Worker — applies batches of changes in event format 1.

First loads are done by the capture worker (setting CAPTURE_FIRST_LOAD of the control plane). The loader
that read the sources from here is gone.
"""
from __future__ import annotations

import logging
import os
import threading
from typing import TYPE_CHECKING

import psycopg2
import pyarrow as pa

import addresses
from sql_names import as_before, pg_name

if TYPE_CHECKING:
    from engine import DuckDBTransformEngine

log = logging.getLogger(__name__)

# Set on SIGTERM and SIGINT.
STOP_EVENT = threading.Event()

PROMETHEUS_PORT = int(os.environ.get("TRANSFORM_WORKER_PROMETHEUS_PORT", "9090"))


def _start_metrics_http_server() -> None:
    """The health check of the image asks this endpoint, so it stays also without metrics of our own."""
    if PROMETHEUS_PORT <= 0:
        return
    try:
        from prometheus_client import start_http_server
        start_http_server(PROMETHEUS_PORT)
        log.info("Prometheus metrics endpoint listening on :%d/metrics", PROMETHEUS_PORT)
    except Exception:
        log.exception("Failed to start Prometheus metrics server on port %d — continuing", PROMETHEUS_PORT)


# ---------------------------------------------------------------------------
# Destination DSN builders — derive a SQLAlchemy-style DSN from a destination
# block produced by the control-plane transform-route endpoint. The block
# shape is:
#   {"connector_type": "postgresql" | "mysql" | "mongodb" | "iceberg" | ...,
#    "connection_config": {"host": ..., "port": ..., "database_name": ...,
#                          "username": ..., "password": <decrypted plaintext>}}
#
# Each builder returns "" when a required field is missing so the caller can
# log + drop the batch instead of raising. The dispatcher returns "" for
# unknown types and for "iceberg" (which is handled by a separate writer).
# ---------------------------------------------------------------------------

def _pg_dsn_from_dest(dest: dict) -> str:
    """Build a PostgreSQL DSN: postgresql://{user}:{password}@{host}:{port}/{database}."""
    cfg = (dest.get("connection_config") or dest.get("config") or {})
    host = cfg.get("host") or ""
    port = cfg.get("port") or 5432
    database = (cfg.get("database_name") or cfg.get("database")
                or cfg.get("dbname") or "")
    user = cfg.get("username") or cfg.get("user") or ""
    password = cfg.get("password") or ""
    if not host or not database or not user:
        return ""
    from urllib.parse import quote_plus
    return (
        f"postgresql://{quote_plus(user)}:{quote_plus(password)}@"
        f"{host}:{port}/{quote_plus(database)}"
    )


def _mysql_dsn_from_dest(dest: dict) -> str:
    """Build a MySQL DSN: mysql+pymysql://{user}:{password}@{host}:{port}/{database}."""
    cfg = (dest.get("connection_config") or dest.get("config") or {})
    host = cfg.get("host") or ""
    port = cfg.get("port") or 3306
    database = (cfg.get("database_name") or cfg.get("database")
                or cfg.get("dbname") or "")
    user = cfg.get("username") or cfg.get("user") or ""
    password = cfg.get("password") or ""
    if not host or not database or not user:
        return ""
    from urllib.parse import quote_plus
    return (
        f"mysql+pymysql://{quote_plus(user)}:{quote_plus(password)}@"
        f"{host}:{port}/{quote_plus(database)}"
    )


def _mongo_dsn_from_dest(dest: dict) -> str:
    """Build a MongoDB URI: mongodb://{user}:{password}@{host}:{port}/{database}?authSource=admin.

    Mirrors the format already used by ``cdc_consumer._do_initial_load_mongodb``
    so the destination side stays consistent with the source side. Returns ""
    when host is missing.
    """
    cfg = (dest.get("connection_config") or dest.get("config") or {})
    host = cfg.get("host") or ""
    port = cfg.get("port") or 27017
    database = (cfg.get("database_name") or cfg.get("database") or "")
    user = cfg.get("username") or cfg.get("user") or ""
    password = cfg.get("password") or ""
    auth_source = (cfg.get("auth_source") if isinstance(cfg.get("auth_source"), str)
                   else "admin") or "admin"
    if not host:
        return ""
    from urllib.parse import quote_plus
    path = f"/{quote_plus(database)}" if database else "/"
    if user and password:
        return (
            f"mongodb://{quote_plus(user)}:{quote_plus(password)}@"
            f"{host}:{port}{path}?authSource={auth_source}"
        )
    return f"mongodb://{host}:{port}{path}?authSource={auth_source}"


def _dest_dsn_from_dest(dest: dict) -> str:
    """Dispatch on destination connector_type and return the right DSN.

    Returns "" for unknown types and for "iceberg" (the Iceberg writer is a
    separate code path that does not use a SQL DSN). Callers must treat an
    empty string as "cannot route this batch" and log + drop.
    """
    ctype = (dest.get("connector_type") or "").lower()
    if ctype in ("postgres", "postgresql"):
        return _pg_dsn_from_dest(dest)
    if ctype == "mysql":
        return _mysql_dsn_from_dest(dest)
    if ctype == "mongodb":
        return _mongo_dsn_from_dest(dest)
    # iceberg / unknown → no SQL DSN
    return ""


def _compact_events_by_pk(events: list, pk_col: str) -> list:
    """Last-event-wins compaction per primary key, same pattern as Kafka log
    compaction — collapses multiple events for the same row within one
    batch into just the final one (preserving each surviving key's original
    relative order). Only matters once ``cdc_batch_mode="per_batch"``
    accumulates more than one event per task (see
    transform-worker/cdc_stream_consumer.py); a no-op for a single-event
    batch.

    Without this, a batch containing e.g. an INSERT followed later by a
    DELETE for the same PK would incorrectly appear in BOTH ``to_upsert``
    and ``to_delete_pks`` below — whichever op happens to be present isn't
    what should win, the LAST one is authoritative. Events with no
    extractable PK (a row missing ``pk_col`` entirely) are kept as-is,
    uncompacted, rather than silently dropped.

    Prefers the event's own ``pk`` field (present for every op including
    DELETE) over reading it out of ``after``/``before`` -- a DELETE with no
    ``before`` image (e.g. MongoDB without changeStreamPreAndPostImages
    enabled on the collection) would otherwise fall through with no
    extractable key.
    """
    if len(events) <= 1:
        return events
    compacted: dict = {}
    order: list = []
    unkeyed: list = []
    for evt in events:
        pk_val = (evt.get("pk") or {}).get(pk_col)
        if pk_val is None:
            row = evt.get("after") or evt.get("before") or {}
            pk_val = row.get(pk_col)
        if pk_val is None:
            unkeyed.append(evt)
            continue
        if pk_val not in compacted:
            order.append(pk_val)
        compacted[pk_val] = evt
    return [compacted[k] for k in order] + unkeyed


class CDCTransformTask:
    """
    Handles a batch of CDC events that have a transform pipeline:
      1. Receive event batch from Redis Streams
      2. PK-compact (last-event-wins) so each row only appears once
      3. Apply transform pipeline via DuckDB
      4. Upsert/delete to the destination (Postgres or Iceberg)
    """

    def __init__(self, engine: "DuckDBTransformEngine", redis_client=None):
        self.engine = engine
        # v1.3.9: optional shared Redis client, threaded into
        # iceberg_writer.get_cached_writer() so the per-table commit mutex
        # (v1.2.33 Bug #21 fix 3) is available for CDC writes too, not just
        # initial loads. None (the pre-v1.3.9 default) means no mutex —
        # unchanged legacy behavior.
        self.redis_client = redis_client

    def run(self, task: dict):
        connection_id = task["connection_id"]
        if task.get("format") == 2:
            # Such a message names no destination, so this path would drop its rows.
            raise RuntimeError("a message in event format 2; set CDC_EVENT_FORMAT=2 for this worker, too")
        events = task.get("events", [])   # list of CDC row dicts
        steps = task.get("transform_steps", [])
        dest = task.get("destination") or {}
        connector_type = dest.get("connector_type") or task.get("dest_connector_type", "postgres")
        schema = task.get("dest_schema", "dw")
        table = task.get("dest_table", "data")
        pk_col = task.get("primary_key", "id")
        source = task.get("source") or {}
        source_schema_name = task.get("source_schema") or ""

        # Derive the destination DSN. Prefer an explicit dest_dsn on the task
        # (legacy path); otherwise build it from the destination block's
        # connection_config via the type-aware dispatcher — the control-plane
        # transform-route endpoint populates connection_config.password with
        # the decrypted plaintext so the worker can build a usable DSN for
        # Postgres / MySQL / MongoDB without the Fernet key. Without this,
        # CDC silently no-ops because dest_dsn is empty and the upsert branch
        # is skipped (see the `elif dest_dsn:` guard below). Unknown
        # destination types return "" so the batch is logged + dropped.
        dest_dsn = task.get("dest_dsn", "")
        if not dest_dsn and connector_type != "iceberg":
            dest_dsn = _dest_dsn_from_dest(dest)
            if dest_dsn:
                log.debug("CDCTransform derived dest_dsn from destination block for connection=%s", connection_id)

        log.info("CDCTransform connection=%s events=%d dest=%s", connection_id, len(events), connector_type)

        if not events:
            return

        # v1.2.22 Bug A fix / Fix C1: fetch the source schema ONCE per task
        # (not per event) and reuse it for every batch. CDC tasks are short
        # so this is a single round-trip to information_schema per task.
        cached_source_schema: "pa.Schema | None" = None
        if connector_type == "iceberg":
            try:
                from iceberg_writer import _get_source_schema
                cached_source_schema = _get_source_schema(source, source_schema_name, table)
            except Exception:
                log.exception("CDCTransform connection=%s _get_source_schema failed — falling back to per-batch inference",
                              connection_id)
                cached_source_schema = None

        # v1.3.9: PK-based last-event-wins compaction before splitting into
        # upsert/delete buckets — see _compact_events_by_pk's docstring for
        # why this must happen BEFORE the split, not after.
        events = _compact_events_by_pk(events, pk_col)

        # Separate INSERT/UPDATE rows from DELETEs
        to_upsert = [e["after"] for e in events if e.get("op") in ("INSERT", "UPDATE") and e.get("after")]
        # Prefer the event's own "pk" field over before[pk_col]: MySQL's
        # binlog always includes a full "before" row image on DELETE, but
        # that's not a safe assumption for every source -- MongoDB change
        # streams only populate full_document_before_change when a
        # collection has changeStreamPreAndPostImages explicitly enabled,
        # so "before" is legitimately None on DELETE by default. Without
        # this, Mongo deletes were silently dropped end-to-end (event
        # arrived, "op": "DELETE" logged, but to_delete_pks stayed empty
        # every time since e.get("before") was always falsy).
        to_delete_pks = []
        for e in events:
            if e.get("op") != "DELETE":
                continue
            pk_val = (e.get("pk") or {}).get(pk_col)
            if pk_val is None and e.get("before"):
                pk_val = e["before"].get(pk_col)
            if pk_val is not None:
                to_delete_pks.append(pk_val)
        # 2026-08-28 perf fix: a binlog INSERT is, by MySQL PK-constraint
        # semantics, PROVABLY a brand-new row — there is no existing row at
        # that PK for the destination's delete-then-append upsert emulation
        # to find. When a compacted batch is 100% INSERT (no UPDATE mixed
        # in), the delete-matching-keys step IcebergWriter.upsert() performs
        # (table.delete(In(pk, keys)) on PyIceberg 0.7.1, which has no
        # native upsert()) is pure wasted file-level work that scales with
        # batch size for zero benefit. Confirmed live: a 20,000-row batch of
        # newly-inserted orders (fresh auto-increment ids, never seen
        # before) took ~306s end to end even with source-side contention
        # cleared — at that rate a realistic CDC backlog catch-up would
        # take days. Skipping the redundant delete for insert-only batches
        # is safe (nothing to delete) and lets append-only writes run at
        # bulk speed; any batch containing even one UPDATE still goes
        # through the full, correct delete+append path.
        upsert_is_pure_insert = bool(to_upsert) and all(
            e.get("op") == "INSERT" for e in events if e.get("op") in ("INSERT", "UPDATE")
        )

        cached_transformed_schema: "pa.Schema | None" = None
        if to_upsert and steps:
            to_upsert, _, cached_transformed_schema = self.engine.execute_pipeline(
                to_upsert, steps, schema=cached_source_schema,
            )

        if connector_type == "iceberg":
            self._apply_to_iceberg(to_upsert, to_delete_pks, dest, table, pk_col,
                                   connection_id=connection_id,
                                   schema=cached_transformed_schema or cached_source_schema,
                                   skip_delete=upsert_is_pure_insert)
        elif dest_dsn:
            self._upsert(to_upsert, to_delete_pks, dest_dsn, schema, table, pk_col)
        else:
            log.error(
                "CDCTransform connection=%s cannot write to %s destination: "
                "no dest_dsn and destination block missing/incomplete or "
                "connector_type unsupported — dropping %d events",
                connection_id, connector_type, len(events),
            )

    def _apply_to_iceberg(self, rows: list[dict], delete_pks: list,
                          dest: dict, table: str, pk_col: str,
                          connection_id: "str | None" = None,
                          schema: "pa.Schema | None" = None,
                          skip_delete: bool = False):
        # v1.3.9: reuse one IcebergWriter per connection_id instead of
        # reconstructing it (full catalog handshake + namespace round-trip)
        # on every task — see get_cached_writer's docstring.
        from iceberg_writer import get_cached_writer
        dest_config = dest.get("connection_config") or dest.get("config") or dest
        identifier_fields = dest_config.get("identifier_fields") or [pk_col]
        writer = get_cached_writer(connection_id, dest_config, redis_client=self.redis_client)
        # Deletes first: a failed one raises and the whole batch is applied again, which
        # must not write the inserts twice. The order is free, because the batch is
        # compacted to one event per key.
        if delete_pks:
            writer.delete(table_name=table,
                          identifier_fields=identifier_fields,
                          delete_keys=delete_pks)
        if rows:
            writer.upsert(rows, table_name=table, identifier_fields=identifier_fields,
                          schema=schema, skip_delete=skip_delete)

    def _upsert(self, rows: list[dict], delete_pks: list,
                dsn: str, schema: str, table: str, pk_col: str):
        if not rows and not delete_pks:
            return

        def name(*parts: str) -> str:  # in a text with %s in it
            return pg_name(*map(as_before, parts)).replace("%", "%%")

        target = name(schema, table)
        given = psycopg2.extensions.parse_dsn(dsn)
        with psycopg2.connect(dsn, **addresses.postgres(given.get("host"), given.get("port"))) as conn:
            with conn.cursor() as cur:
                if rows:
                    columns = list(rows[0].keys())
                    names = [name(c) for c in columns]
                    placeholders = ", ".join(["%s"] * len(columns))
                    update_clause = ", ".join(f"{name(c)} = EXCLUDED.{name(c)}" for c in columns if c != pk_col)
                    sql = (
                        f"INSERT INTO {target} ({', '.join(names)}) "
                        f"VALUES ({placeholders}) "
                        f"ON CONFLICT ({name(pk_col)}) DO UPDATE SET {update_clause}"
                    )
                    cur.executemany(sql, [tuple(r.values()) for r in rows])

                if delete_pks:
                    cur.execute(
                        f"DELETE FROM {target} WHERE {name(pk_col)} = ANY(%s)",
                        (delete_pks,),
                    )
                conn.commit()
