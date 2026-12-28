"""
Sources API Endpoints
Manages source database configurations for data ingestion
"""

from fastapi import APIRouter, Depends, HTTPException, status, Query
from sqlalchemy.orm import Session, joinedload
from sqlalchemy import select, func, and_, or_
from typing import Optional
from uuid import UUID
from datetime import datetime, timezone
import logging
import time
import math

from app.utils.soft_delete import released_name
from app.utils.config_merge import merge_config, merge_security_config
from app.utils import db_tls, stored_secrets
from app.utils.db_tester import pg_address
from app.database import get_db
from app.services import sink_stats
from app import connectors
from app.auth.rules_right import keep_directory, may_set_rules
from app.services.platform import connect_settings
from app.services.supported_connectors import require_supported
from app.models.source_destination import Source
from app.models.connector import ConnectorDefinition
from app.models.connection import Connection
from app.models.auth import User
from app.schemas.source import (
    SourceCreate,
    SourceUpdate,
    SourceResponse,
    SourceListResponse,
    ConnectionTestRequest,
    ConnectionTestResponse,
    SchemaDiscoveryResponse,
    SchemaInfo,
    TableInfo,
    TableSchemaRequest,
    TableSchemaResponse,
    ColumnInfo,
    CDCConfigRequest,
    CDCConfigResponse,
    SourceStats,
)
from app.auth.dependencies import get_current_user, require_any_permission, require_permission
from app.auth.outside_calls import one_of_few
from app.auth.scope import beside, in_reach
from app.services.audit_log import record_audit
from app.services.platform import capture_slots, capture_table_checks, capture_tunnel, mongo_options, moved_login


router = APIRouter()
log = logging.getLogger(__name__)
# For everything that opens a connection to a server outside.
may_connect = require_any_permission(["sources:create", "sources:update"])


# ============================================================================
# Helper Functions
# ============================================================================

def _encrypt_password(password: str) -> str:
    """Encrypt password using Fernet symmetric encryption.
    Always stores the raw (un-encoded) password so URI builders can encode correctly.
    """
    from urllib.parse import unquote
    from app.utils.crypto import encrypt_secret
    # Normalise: if the user pasted an already URL-encoded password (e.g. Devusr%40123)
    # store the decoded form so quote_plus() doesn't double-encode it later.
    return encrypt_secret(unquote(password or ""))


def _decrypt_password(encrypted: str) -> str:
    """Decrypt password using Fernet encryption from crypto utils"""
    if not encrypted:
        return ""
    from app.services.keys.store import KeyUnavailable
    from app.utils.crypto import decrypt_secret
    try:
        return decrypt_secret(encrypted)
    except KeyUnavailable:
        raise
    except Exception:
        # Fallback for legacy prefix format
        if encrypted.startswith("encrypted_"):
            return encrypted[10:]
        return encrypted


def _get_source_by_id(db: Session, source_id: UUID, user: User) -> Source:
    """Get source by ID with tenant filtering.

    Superusers open the sources of every customer.
    """
    stmt = select(Source).where(
        Source.source_id == source_id, in_reach(Source, user), Source.is_deleted == False).options(joinedload(Source.connector_definition))

    source = db.execute(stmt).scalar_one_or_none()
    if not source:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Source {source_id} not found"
        )
    return source


def _require_readable(connector_type: str, ssh_config: Optional[dict], ssl_enabled: Optional[bool], ssl_config: Optional[dict], config: Optional[dict]) -> None:
    if reason := capture_tunnel.why_not(connector_type, ssh_config, ssl_enabled, ssl_config, config):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=reason)


def _require_honoured(connector_type: str, config: Optional[dict], ssl_enabled: Optional[bool], ssl_config: Optional[dict]) -> None:
    if reason := capture_tunnel.not_honoured(connector_type, config, ssl_enabled, ssl_config):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=reason)


def _reached_by(source: Source) -> dict:
    return {key: getattr(source, key) for key in ("host", "port", "username", "ssl_enabled", "ssl_config", "ssh_config", "config")}


def _maybe_activate_source(source: Source, db: Session) -> bool:
    """
    Auto-activate a source if all readiness criteria are met:
    1. Connection test has passed
    2. Schema discovery has run and found tables
    Returns True if status was changed to active.
    """
    if source.status != "draft":
        return False

    connection_ok = source.connection_test_status == "success"
    cache = source.discovery_cache or {}
    total_tables = sum(
        len(s.get("tables", []))
        for s in cache.get("schemas", [])
    )
    schemas_ok = source.last_discovery_at is not None and total_tables > 0

    if connection_ok and schemas_ok:
        source.status = "active"
        source.updated_at = datetime.now(timezone.utc)
        db.flush()
        log.info("Source %s auto-activated (connection OK, %d tables discovered)", source.source_id, total_tables)
        # Phase 2: (re)compute cdc-worker pod assignment for this source's
        # type now that it's newly active, so it's immediately shardable
        # instead of waiting for the next heartbeat-triggered rebalance
        # (see app/services/source_assignment.py). Never blocks activation
        # on a provisioning/K8s hiccup -- mirrors the
        # committer_provisioner.ensure_committer call-site convention in
        # app/api/connections.py.
        try:
            from app.services.source_assignment import rebalance_source_type
            connector_type = (
                source.connector_definition.connector_type
                if source.connector_definition else None
            )
            rebalance_source_type(db, connector_type)
        except Exception:
            log.exception(
                "source_assignment: rebalance failed after activating source %s — "
                "worker(s) will fall back to single-worker mode until the next "
                "successful rebalance",
                source.source_id,
            )
        return True
    return False


def _test_database_connection(
    connector_type: str,
    host: str,
    port: int,
    database_name: str,
    username: str,
    password: str,
    ssl_enabled: bool,
    ssl_config: dict,
    ssh_config: Optional[dict] = None,
    extra_config: Optional[dict] = None,
) -> tuple[bool, str, Optional[int]]:
    """
    Test database connection using the real driver for the given connector_type.
    Returns: (success, message, latency_ms)
    """
    from app.utils.db_tester import test_connection
    connector = connectors.find("source", connector_type)
    if connector:
        try:
            plain = connect_settings.unseal(connect_settings.of(extra_config))
            return True, "Connected", connect_settings.check(connector, plain)
        except (connect_settings.Invalid, connect_settings.Unavailable) as exc:
            return False, str(exc), None
    if reason := capture_tunnel.why_not(connector_type, ssh_config, ssl_enabled, ssl_config, extra_config):
        return False, reason, None
    return test_connection(
        connector_type=connector_type,
        host=host,
        port=port,
        database_name=database_name,
        username=username,
        password=password,
        ssl_enabled=ssl_enabled,
        ssl_config=ssl_config,
        ssh_config=ssh_config,
        extra_config=extra_config,
    )


def _discover_database_schemas(
    connector_type: str,
    host: str,
    port: int,
    database_name: str,
    username: str,
    password: str,
    ssl_enabled: bool,
    ssl_config: dict,
    ssh_config: dict = None,
    extra_config: dict = None,
) -> dict:
    """
    Introspect the source database and return a discovery cache dict.

    Spec §3: 'Upon source registration the engine introspects the database to retrieve:
    schemas/tables, column names, types, nullability, defaults, JSON column detection
    and primary keys.'
    """
    connector = connectors.find("source", connector_type)
    if connector:
        try:
            return connect_settings.discover(connector, connect_settings.unseal(connect_settings.of(extra_config)))
        except connect_settings.Invalid as exc:
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
        except connect_settings.Unavailable as exc:
            raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc)) from exc
    _require_readable(connector_type, ssh_config, ssl_enabled, ssl_config, extra_config)
    try:
        ct = (connector_type or "").lower()
        if ct in ("mysql", "mysql-binlog", "mariadb"):
            return _discover_mysql(host, port or 3306, database_name, username, password, ssh_config, ssl_enabled, ssl_config)
        elif ct in ("postgresql", "postgres", "postgres-wal"):
            return _discover_postgres(host, port or 5432, database_name, username, password, ssh_config, extra_config, ssl_enabled, ssl_config)
        elif ct in ("mongodb", "mongo"):
            return _discover_mongodb(host, port or 27017, database_name, username, password, ssh_config, extra_config, ssl_enabled, ssl_config)
    except Exception as exc:
        log.exception("Schema discovery failed for %s@%s:%s — %s", connector_type, host, port, exc)
        return {"schemas": [], "error": f"The tables could not be read: {exc}"}
    return {"schemas": []}


def _detect_json_column(data_type: str) -> bool:
    """Return True if column is known JSON type or text that may contain JSON."""
    return data_type.lower() in ("json", "jsonb", "text", "longtext", "mediumtext", "clob")


def _discover_mysql(host: str, port: int, database_name: str, username: str, password: str, ssh_config: dict = None,
                    ssl_enabled: bool = False, ssl_config: dict = None) -> dict:
    """Query information_schema for MySQL schema structure."""
    from app.utils.ssh_tunnel import source_tunnel
    import pymysql

    with source_tunnel(ssh_config, host, port) as (bind_host, bind_port):
        conn = db_tls.mysql_connect(
            ssl_enabled, ssl_config, host=bind_host, port=bind_port, user=username, password=password,
            database="information_schema", connect_timeout=10, read_timeout=60, write_timeout=10,
        )
        schemas: dict = {}
        try:
            with conn.cursor(pymysql.cursors.DictCursor) as cur:
                # Get tables
                cur.execute(
                    "SELECT TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE, TABLE_ROWS "
                    "FROM TABLES WHERE TABLE_SCHEMA = %s AND TABLE_TYPE IN ('BASE TABLE', 'VIEW')",
                    (database_name,)
                )
                for row in cur.fetchall():
                    s = row["TABLE_SCHEMA"]
                    t = row["TABLE_NAME"]
                    schemas.setdefault(s, {})[t] = {
                        "schema_name": s, "table_name": t,
                        "table_type": row["TABLE_TYPE"],
                        "row_count": None if row["TABLE_ROWS"] is None else int(row["TABLE_ROWS"]),
                        "row_count_estimated": row["TABLE_ROWS"] is not None,
                        "columns": [], "primary_keys": [],
                    }

                # Get columns
                cur.execute(
                    "SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, DATA_TYPE, "
                    "IS_NULLABLE, COLUMN_DEFAULT, COLUMN_KEY, CHARACTER_MAXIMUM_LENGTH "
                    "FROM COLUMNS WHERE TABLE_SCHEMA = %s ORDER BY ORDINAL_POSITION",
                    (database_name,)
                )
                for row in cur.fetchall():
                    key = (row["TABLE_SCHEMA"], row["TABLE_NAME"])
                    if key[0] in schemas and key[1] in schemas[key[0]]:
                        schemas[key[0]][key[1]]["columns"].append({
                            "column_name": row["COLUMN_NAME"],
                            "data_type": row["DATA_TYPE"],
                            "is_nullable": row["IS_NULLABLE"] == "YES",
                            "is_primary_key": row["COLUMN_KEY"] == "PRI",
                            "default_value": row["COLUMN_DEFAULT"],
                            "character_maximum_length": row["CHARACTER_MAXIMUM_LENGTH"],
                            "is_json_candidate": _detect_json_column(row["DATA_TYPE"]),
                        })
                        if row["COLUMN_KEY"] == "PRI":
                            schemas[key[0]][key[1]]["primary_keys"].append(row["COLUMN_NAME"])
        finally:
            conn.close()

    return {"schemas": [
        {"schema_name": sn, "tables": list(tables.values())}
        for sn, tables in schemas.items()
    ]}


def _discover_postgres(host: str, port: int, database_name: str, username: str, password: str, ssh_config: dict = None, extra_config: dict = None,
                       ssl_enabled: bool = False, ssl_config: dict = None) -> dict:
    """Query information_schema for PostgreSQL schema structure.

    v1.2.10: if a ``publication`` is configured in ``extra_config`` (the
    seeded pg source uses ``fusion_pub``), prefer listing tables from
    ``pg_publication_tables`` so the discovery surface matches what the
    CDC worker will actually stream.  We still fall back to the broad
    ``information_schema.tables`` scan when no publication is configured
    or the publication lookup returns nothing.
    """
    from app.utils.ssh_tunnel import source_tunnel
    import psycopg2
    import psycopg2.extras

    extra_config = extra_config or {}
    publication = (extra_config.get("publication") or extra_config.get("publication_name") or "").strip()

    with source_tunnel(ssh_config, host, port) as (bind_host, bind_port), db_tls.postgres(ssl_enabled, ssl_config) as tls:
        conn = psycopg2.connect(
            **pg_address(host, bind_host, bind_port), dbname=database_name, user=username,
            password=password, connect_timeout=10, **tls,
        )
        schemas: dict = {}
        try:
            with conn.cursor(cursor_factory=psycopg2.extras.DictCursor) as cur:
                cur.execute("SET statement_timeout = '60s'")
                # Tables — prefer publication membership when configured.
                listed_tables = False
                if publication:
                    try:
                        cur.execute(
                            "SELECT schemaname, tablename "
                            "FROM pg_publication_tables "
                            "WHERE pubname = %s "
                            "ORDER BY schemaname, tablename",
                            (publication,),
                        )
                        pub_rows = cur.fetchall()
                        for row in pub_rows:
                            s, t = row["schemaname"], row["tablename"]
                            schemas.setdefault(s, {})[t] = {
                                "schema_name": s, "table_name": t,
                                "table_type": "BASE TABLE",
                                "row_count": None, "row_count_estimated": False, "columns": [], "primary_keys": [],
                            }
                        listed_tables = bool(pub_rows)
                    except Exception as pub_exc:
                        log.warning(
                            "pg_publication_tables lookup failed for pub=%s — falling back to information_schema: %s",
                            publication, pub_exc,
                        )

                if not listed_tables:
                    # Fallback: list all user tables.
                    cur.execute(
                        "SELECT table_schema, table_name, table_type "
                        "FROM information_schema.tables "
                        "WHERE table_schema NOT IN ('pg_catalog', 'information_schema') "
                        "ORDER BY table_schema, table_name"
                    )
                    for row in cur.fetchall():
                        s, t = row["table_schema"], row["table_name"]
                        schemas.setdefault(s, {})[t] = {
                            "schema_name": s, "table_name": t,
                            "table_type": row["table_type"],
                            "row_count": None, "row_count_estimated": False, "columns": [], "primary_keys": [],
                        }

                # How many rows PostgreSQL thinks each table has. Never counted: no figure (the
                # planner says -1, older versions 0 without a page).
                cur.execute(
                    "SELECT n.nspname, c.relname, c.reltuples::bigint FROM pg_catalog.pg_class c "
                    "JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace "
                    "WHERE c.relkind IN ('r', 'm') AND (c.reltuples > 0 OR (c.reltuples = 0 AND c.relpages > 0))"
                )
                for s, t, rows in cur.fetchall():
                    if t in schemas.get(s, {}):
                        schemas[s][t].update(row_count=rows, row_count_estimated=True)

                # Collect PK info
                cur.execute(
                    "SELECT tc.table_schema, tc.table_name, kcu.column_name "
                    "FROM information_schema.table_constraints tc "
                    "JOIN information_schema.key_column_usage kcu "
                    "  ON tc.constraint_name = kcu.constraint_name "
                    "  AND tc.table_schema = kcu.table_schema "
                    "WHERE tc.constraint_type = 'PRIMARY KEY'"
                )
                pk_map: dict = {}
                for row in cur.fetchall():
                    pk_map.setdefault((row["table_schema"], row["table_name"]), set()).add(row["column_name"])

                # Columns
                cur.execute(
                    "SELECT c.table_schema, c.table_name, c.column_name, c.data_type, "
                    "c.is_nullable, c.column_default, c.character_maximum_length "
                    "FROM information_schema.columns c "
                    "WHERE c.table_schema NOT IN ('pg_catalog', 'information_schema') "
                    "ORDER BY c.table_schema, c.table_name, c.ordinal_position"
                )
                for row in cur.fetchall():
                    s, t = row["table_schema"], row["table_name"]
                    if s in schemas and t in schemas[s]:
                        is_pk = row["column_name"] in pk_map.get((s, t), set())
                        schemas[s][t]["columns"].append({
                            "column_name": row["column_name"],
                            "data_type": row["data_type"],
                            "is_nullable": row["is_nullable"] == "YES",
                            "is_primary_key": is_pk,
                            "default_value": row["column_default"],
                            "character_maximum_length": row["character_maximum_length"],
                            "is_json_candidate": _detect_json_column(row["data_type"]),
                        })
                        if is_pk:
                            schemas[s][t]["primary_keys"].append(row["column_name"])
        finally:
            conn.close()

    return {"schemas": [
        {"schema_name": sn, "tables": list(tables.values())}
        for sn, tables in schemas.items()
    ]}


def _discover_mongodb(host: str, port: int, database_name: str, username: str, password: str, ssh_config: dict = None, extra_config: dict = None,
                      ssl_enabled: bool = False, ssl_config: dict = None) -> dict:
    """
    Parallel, timeout-safe MongoDB schema discovery.

    Sampling strategy (per collection):
      1. estimated_document_count()  — instant (metadata, no scan)
      2a. If count ≤ sample_size     → find({}) all docs, maxTimeMS=per_col_timeout
      2b. If count >  sample_size    → $sample aggregation (O(√n), very fast for large)
      2c. $sample timeout/error      → find({}).limit(sample_size) maxTimeMS=per_col_timeout
      2d. find timeout               → find_one() — at minimum get field names

    Type resolution (vote-based across N sampled docs):
      bool > int > float > str, with numeric-family widening.
      Cross-family conflicts → TEXT (safe catch-all).

    All collections sampled concurrently (ThreadPoolExecutor) so a database
    with 50 collections still finishes in seconds, not minutes.
    """
    from app.utils.ssh_tunnel import is_wanted, source_tunnel
    from collections import defaultdict, Counter
    from concurrent.futures import ThreadPoolExecutor, as_completed, TimeoutError as FuturesTimeout

    # ── BSON / Python type → Postgres type ───────────────────────────────────
    _PY_TO_PG = {
        "bool":        "BOOLEAN",
        "int":         "BIGINT",
        "float":       "DOUBLE PRECISION",
        "str":         "TEXT",
        "bytes":       "TEXT",
        "datetime":    "TIMESTAMPTZ",
        "Decimal128":  "NUMERIC",
        "ObjectId":    "TEXT",
        "Binary":      "TEXT",
        "Timestamp":   "BIGINT",
        "Int64":       "BIGINT",
        "Int32":       "BIGINT",
        "Regex":       "TEXT",
        "DBRef":       "TEXT",
        "UUID":        "UUID",
        "uuid":        "UUID",
        "dict":        "JSONB",
        "OrderedDict": "JSONB",
        "list":        "JSONB",
        "tuple":       "JSONB",
        "NoneType":    None,
    }
    _NUMERIC = frozenset({"BOOLEAN", "INTEGER", "BIGINT", "DOUBLE PRECISION", "NUMERIC"})
    _RANK    = {"BOOLEAN": 0, "INTEGER": 1, "BIGINT": 2,
                "DOUBLE PRECISION": 3, "NUMERIC": 4, "TIMESTAMPTZ": 10,
                "UUID": 11, "JSONB": 12, "TEXT": 99}

    def _py_type(v):
        if v is None:            return None
        if isinstance(v, bool):  return "BOOLEAN"
        if isinstance(v, int):   return "BIGINT"
        if isinstance(v, float): return "DOUBLE PRECISION"
        if isinstance(v, str):   return "TEXT"
        return _PY_TO_PG.get(type(v).__name__)

    def _resolve(votes: dict) -> str:
        clean = {t: c for t, c in votes.items() if t is not None}
        if not clean:
            return "TEXT"
        unique = set(clean.keys())
        if len(unique) == 1:
            return next(iter(unique))
        if unique.issubset(_NUMERIC):
            return max(unique, key=lambda t: _RANK.get(t, 0))
        return "TEXT"

    def _infer(docs):
        votes = defaultdict(Counter)
        for doc in docs:
            for k, v in doc.items():
                votes[k][_py_type(v)] += 1
        return {f: _resolve(dict(cnt)) for f, cnt in votes.items()}

    extra = extra_config or {}
    sample_size     = int(extra.get("sample_size") or 500)
    sample_size     = max(50, min(sample_size, 10000))
    # Per-collection timeout: generous but bounded so one slow collection can't block all
    per_col_timeout = max(500, min(int(extra.get("discovery_timeout_ms") or 5000), 60_000))

    with (source_tunnel(ssh_config, host, port) as (bind_host, bind_port),
          mongo_options.client(bind_host, bind_port, database_name, username, password, extra,
                               is_wanted(ssh_config), ssl_enabled, ssl_config) as client):
        db     = client[database_name]

        col_names = db.list_collection_names()

        def _sample_collection(col_name: str) -> dict:
            """Sample one collection and return its schema info."""
            try:
                col      = db[col_name]
                est      = col.estimated_document_count()
                docs     = []

                if est <= sample_size:
                    # Fetch all docs (small collection)
                    try:
                        docs = list(col.find({}).max_time_ms(per_col_timeout))
                    except Exception:
                        docs = []
                else:
                    # Try $sample (O(√n) on large collections)
                    try:
                        docs = list(col.aggregate(
                            [{"$sample": {"size": sample_size}}],
                            maxTimeMS=per_col_timeout,
                            allowDiskUse=True,
                        ))
                    except Exception:
                        # Fallback 1: sequential limit scan
                        try:
                            docs = list(col.find({}).limit(sample_size).max_time_ms(per_col_timeout))
                        except Exception:
                            # Fallback 2: at minimum grab one doc for field names
                            try:
                                one = col.find_one({})
                                docs = [one] if one else []
                            except Exception:
                                docs = []

                typed_schema = _infer(docs)

                columns = [
                    {
                        "column_name":            k,
                        "data_type":              v,           # Postgres type string
                        "python_type":            None,        # not needed downstream
                        "is_nullable":            True,
                        "is_primary_key":         k == "_id",
                        "default_value":          None,
                        "character_maximum_length": None,
                        "is_json_candidate":      v == "JSONB",
                        "sample_count":           len(docs),
                    }
                    for k, v in typed_schema.items()
                ]
                # Guarantee _id is present even if missing from all sample docs
                if not any(c["column_name"] == "_id" for c in columns):
                    columns.insert(0, {
                        "column_name": "_id", "data_type": "TEXT",
                        "python_type": None, "is_nullable": False,
                        "is_primary_key": True, "default_value": None,
                        "character_maximum_length": None,
                        "is_json_candidate": False, "sample_count": len(docs),
                    })

                return {
                    "schema_name": database_name,
                    "table_name":  col_name,
                    "table_type":  "COLLECTION",
                    "row_count":   est,
                    "row_count_estimated": True,
                    "sample_count": len(docs),
                    "columns":     columns,
                    "primary_keys": ["_id"],
                }
            except Exception as col_exc:
                log.warning("MongoDB discovery: collection %s skipped — %s", col_name, col_exc)
                return {
                    "schema_name": database_name, "table_name": col_name,
                    "table_type": "COLLECTION", "row_count": None,
                    "sample_count": 0, "columns": [], "primary_keys": ["_id"],
                    "error": str(col_exc),
                }

        # ── Parallel collection sampling ─────────────────────────────────
        tables = []
        max_workers = min(8, max(1, len(col_names)))    # cap at 8 parallel threads
        total_timeout = max(30, len(col_names) * 4)     # generous total cap

        with ThreadPoolExecutor(max_workers=max_workers, thread_name_prefix="mongo-discover") as pool:
            futures = {pool.submit(_sample_collection, n): n for n in col_names}
            for future in as_completed(futures, timeout=total_timeout):
                try:
                    tables.append(future.result(timeout=per_col_timeout / 1000 + 2))
                except Exception as fe:
                    col_name = futures[future]
                    log.warning("MongoDB discovery future failed for %s: %s", col_name, fe)
                    tables.append({
                        "schema_name": database_name, "table_name": col_name,
                        "table_type": "COLLECTION", "row_count": None,
                        "sample_count": 0, "columns": [], "primary_keys": ["_id"],
                        "error": str(fe),
                    })

        tables.sort(key=lambda t: t["table_name"])
        return {"schemas": [{"schema_name": database_name, "tables": tables}]}


def _get_table_schema(
    connector_type: str,
    host: str,
    port: int,
    database_name: str,
    username: str,
    password: str,
    schema_name: str,
    table_name: str,
    ssl_enabled: bool,
    ssl_config: dict,
    ssh_config: dict = None,
) -> dict:
    """
    Get detailed schema for a specific table (columns, types, PKs, indexes).
    Spec §3: real column introspection for schema evolution baseline.
    """
    try:
        ct = (connector_type or "").lower()
        if ct in ("mysql", "mysql-binlog", "mariadb"):
            return _get_table_schema_mysql(
                host, port or 3306, database_name, username, password, schema_name, table_name, ssh_config, ssl_enabled, ssl_config
            )
        elif ct in ("postgresql", "postgres", "postgres-wal"):
            return _get_table_schema_postgres(
                host, port or 5432, database_name, username, password, schema_name, table_name, ssh_config, ssl_enabled, ssl_config
            )
    except Exception as exc:
        log.exception("Table schema introspection failed for %s.%s@%s:%s — %s", schema_name, table_name, host, port, exc)

    return {"schema_name": schema_name, "table_name": table_name, "columns": [], "primary_keys": [], "indexes": []}


def _get_table_schema_mysql(
    host: str, port: int, database_name: str, username: str, password: str,
    schema_name: str, table_name: str, ssh_config: dict = None, ssl_enabled: bool = False, ssl_config: dict = None,
) -> dict:
    from app.utils.ssh_tunnel import source_tunnel
    import pymysql

    with source_tunnel(ssh_config, host, port) as (bind_host, bind_port):
        conn = db_tls.mysql_connect(
            ssl_enabled, ssl_config, host=bind_host, port=bind_port, user=username, password=password,
            database="information_schema", connect_timeout=10, read_timeout=60, write_timeout=10,
        )
        columns, primary_keys, indexes = [], [], []
        try:
            with conn.cursor(pymysql.cursors.DictCursor) as cur:
                cur.execute(
                    "SELECT COLUMN_NAME, DATA_TYPE, IS_NULLABLE, COLUMN_DEFAULT, "
                    "COLUMN_KEY, CHARACTER_MAXIMUM_LENGTH "
                    "FROM COLUMNS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s "
                    "ORDER BY ORDINAL_POSITION",
                    (schema_name, table_name),
                )
                for row in cur.fetchall():
                    is_pk = row["COLUMN_KEY"] == "PRI"
                    columns.append({
                        "column_name": row["COLUMN_NAME"],
                        "data_type": row["DATA_TYPE"],
                        "is_nullable": row["IS_NULLABLE"] == "YES",
                        "is_primary_key": is_pk,
                        "default_value": row["COLUMN_DEFAULT"],
                        "character_maximum_length": row["CHARACTER_MAXIMUM_LENGTH"],
                        "is_json_candidate": _detect_json_column(row["DATA_TYPE"]),
                    })
                    if is_pk:
                        primary_keys.append(row["COLUMN_NAME"])

                cur.execute(
                    "SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE "
                    "FROM STATISTICS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s "
                    "ORDER BY INDEX_NAME, SEQ_IN_INDEX",
                    (schema_name, table_name),
                )
                idx_map: dict = {}
                for row in cur.fetchall():
                    idx_map.setdefault(row["INDEX_NAME"], {"columns": [], "is_unique": not row["NON_UNIQUE"]})
                    idx_map[row["INDEX_NAME"]]["columns"].append(row["COLUMN_NAME"])
                indexes = [{"index_name": n, **v} for n, v in idx_map.items()]
        finally:
            conn.close()
    return {"schema_name": schema_name, "table_name": table_name,
            "columns": columns, "primary_keys": primary_keys, "indexes": indexes}


def _get_table_schema_postgres(
    host: str, port: int, database_name: str, username: str, password: str,
    schema_name: str, table_name: str, ssh_config: dict = None, ssl_enabled: bool = False, ssl_config: dict = None,
) -> dict:
    from app.utils.ssh_tunnel import source_tunnel
    import psycopg2
    import psycopg2.extras

    with source_tunnel(ssh_config, host, port) as (bind_host, bind_port), db_tls.postgres(ssl_enabled, ssl_config) as tls:
        conn = psycopg2.connect(
            **pg_address(host, bind_host, bind_port), dbname=database_name, user=username,
            password=password, connect_timeout=10, **tls,
        )
        columns, primary_keys, indexes = [], [], []
        try:
            with conn.cursor(cursor_factory=psycopg2.extras.DictCursor) as cur:
                cur.execute("SET statement_timeout = '60s'")
                cur.execute(
                    "SELECT column_name, data_type, is_nullable, column_default, "
                    "character_maximum_length "
                    "FROM information_schema.columns "
                    "WHERE table_schema = %s AND table_name = %s "
                    "ORDER BY ordinal_position",
                    (schema_name, table_name),
                )
                col_rows = cur.fetchall()
                cur.execute(
                    "SELECT kcu.column_name FROM information_schema.table_constraints tc "
                    "JOIN information_schema.key_column_usage kcu "
                    "  ON tc.constraint_name = kcu.constraint_name "
                    "  AND tc.table_schema = kcu.table_schema "
                    "WHERE tc.constraint_type = 'PRIMARY KEY' "
                    "AND tc.table_schema = %s AND tc.table_name = %s",
                    (schema_name, table_name),
                )
                pk_cols = {row["column_name"] for row in cur.fetchall()}
                for row in col_rows:
                    is_pk = row["column_name"] in pk_cols
                    columns.append({
                        "column_name": row["column_name"],
                        "data_type": row["data_type"],
                        "is_nullable": row["is_nullable"] == "YES",
                        "is_primary_key": is_pk,
                        "default_value": row["column_default"],
                        "character_maximum_length": row["character_maximum_length"],
                        "is_json_candidate": _detect_json_column(row["data_type"]),
                    })
                    if is_pk:
                        primary_keys.append(row["column_name"])
        finally:
            conn.close()
    return {"schema_name": schema_name, "table_name": table_name,
            "columns": columns, "primary_keys": primary_keys, "indexes": indexes}


# ============================================================================
# CRUD Endpoints
# ============================================================================

@router.post("", status_code=status.HTTP_201_CREATED, response_model=SourceResponse)
async def create_source(
    source: SourceCreate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("sources:create"))
):
    """
    Create a new source connection
    
    Requires: sources:create permission
    """
    # Verify connector definition exists
    stmt = select(ConnectorDefinition).where(
        and_(
            ConnectorDefinition.connector_id == source.connector_definition_id,
            ConnectorDefinition.category == "source",
            ConnectorDefinition.is_active == True
        )
    )
    connector_def = db.execute(stmt).scalar_one_or_none()
    if not connector_def:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail="Connector definition not found or not a source type"
        )
    require_supported(connector_def)
    if connectors.find("source", connector_def.connector_type):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Create this source with POST /api/v1/connect/sources")
    
    _require_readable(connector_def.connector_type, source.ssh_config, source.ssl_enabled, source.ssl_config, source.config)
    _require_honoured(connector_def.connector_type, source.config, source.ssl_enabled, source.ssl_config)

    # Check for duplicate name in tenant
    stmt = select(Source).where(
        and_(
            Source.source_name == source.source_name,
            beside(Source, current_user.bank_id, current_user.sub_tenant_id),
            Source.is_deleted == False
        )
    )
    existing = db.execute(stmt).scalar_one_or_none()
    if existing:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Source with name '{source.source_name}' already exists"
        )
    
    # Create source
    db_source = Source(
        source_name=source.source_name,
        connector_definition_id=source.connector_definition_id,
        connector_version=source.connector_version,
        host=source.host,
        port=source.port,
        database_name=source.database_name,
        username=source.username,
        password_encrypted=_encrypt_password(source.password),
        ssl_enabled=source.ssl_enabled,
        ssl_config=source.ssl_config or {},
        ssh_config=source.ssh_config or {},
        config=source.config or {},
        status="draft",
        bank_id=current_user.bank_id,
        sub_tenant_id=current_user.sub_tenant_id,
        created_by=current_user.user_id,
    )
    
    db.add(db_source)
    db.commit()
    db.refresh(db_source)

    record_audit(
        db,
        "source.create",
        user=current_user,
        resource_type="source",
        resource_id=str(db_source.source_id),
        details={"source_name": db_source.source_name, "connector_type": connector_def.connector_type},
    )

    # Load connector definition for response
    db.refresh(db_source, attribute_names=['connector_definition'])
    
    # Build response
    response = SourceResponse.from_orm(db_source)
    response.connector_definition_name = connector_def.connector_name
    response.connector_definition_type = connector_def.connector_type
    
    return response


@router.get("", response_model=SourceListResponse)
async def list_sources(
    status: Optional[str] = Query(None, description="Filter by status"),
    connector_type: Optional[str] = Query(None, description="Filter by connector type"),
    connector_definition_id: Optional[UUID] = Query(None, description="Filter by connector definition"),
    search: Optional[str] = Query(None, description="Search in source name"),
    page: int = Query(1, ge=1, description="Page number"),
    page_size: int = Query(50, ge=1, le=100, description="Items per page"),
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user)
):
    """
    List sources with filtering and pagination
    
    Automatically filtered by user's tenant
    """
    # Build base query with tenant filtering
    stmt = select(Source).where(
        and_(
            in_reach(Source, current_user),
            Source.is_deleted == False
        )
    ).options(joinedload(Source.connector_definition))
    
    # Apply filters
    if status:
        stmt = stmt.where(Source.status == status)
    
    if connector_definition_id:
        stmt = stmt.where(Source.connector_definition_id == connector_definition_id)
    
    if connector_type:
        stmt = stmt.join(ConnectorDefinition).where(
            ConnectorDefinition.connector_type == connector_type
        )
    
    if search:
        stmt = stmt.where(Source.source_name.ilike(f"%{search}%"))
    
    # Get total count
    count_stmt = select(func.count()).select_from(stmt.subquery())
    total = db.execute(count_stmt).scalar()
    
    # Apply pagination
    stmt = stmt.offset((page - 1) * page_size).limit(page_size)
    
    # Execute query
    sources = db.execute(stmt).scalars().all()
    
    # Build responses
    source_responses = []
    for source in sources:
        response = SourceResponse.from_orm(source)
        response.connector_definition_name = source.connector_definition.connector_name
        response.connector_definition_type = source.connector_definition.connector_type
        source_responses.append(response)
    
    total_pages = math.ceil(total / page_size) if total > 0 else 0
    
    return SourceListResponse(
        sources=source_responses,
        total=total,
        page=page,
        page_size=page_size,
        total_pages=total_pages
    )


@router.get("/{source_id}", response_model=SourceResponse)
async def get_source(
    source_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user)
):
    """
    Get source details by ID
    
    Automatically filtered by user's tenant
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    response = SourceResponse.from_orm(source)
    response.connector_definition_name = source.connector_definition.connector_name
    response.connector_definition_type = source.connector_definition.connector_type
    
    return response


@router.patch("/{source_id}", response_model=SourceResponse)
async def update_source(
    source_id: UUID,
    source_update: SourceUpdate,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("sources:update"))
):
    """
    Update source configuration
    
    Requires: sources:update permission
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    if connect_settings.of(source.config) is not None and set(source_update.dict(exclude_unset=True)) - {"source_name", "status"}:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Change these settings with PATCH /api/v1/connect/sources")

    # Check for duplicate name if name is being updated
    if source_update.source_name and source_update.source_name != source.source_name:
        stmt = select(Source).where(
            and_(
                Source.source_name == source_update.source_name,
                beside(Source, source.bank_id, source.sub_tenant_id),
                Source.source_id != source_id,
                Source.is_deleted == False
            )
        )
        existing = db.execute(stmt).scalar_one_or_none()
        if existing:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail=f"Source with name '{source_update.source_name}' already exists"
            )
    
    # Update fields
    update_data = source_update.dict(exclude_unset=True)
    
    password = update_data.pop('password', None)
    if moved_login.given(password):
        update_data['password_encrypted'] = _encrypt_password(password)

    # Merge the JSON settings instead of replacing them (see utils/config_merge).
    if 'config' in update_data:
        update_data['config'] = merge_config(source.config, update_data['config'] or {})
    if 'ssl_config' in update_data:
        update_data['ssl_config'] = merge_security_config(source.ssl_config, update_data['ssl_config'])
    if 'ssh_config' in update_data:
        update_data['ssh_config'] = capture_tunnel.merged(source.ssh_config, update_data['ssh_config'])
    if {'config', 'ssl_enabled', 'ssl_config', 'ssh_config'} & set(update_data):
        now = {key: update_data.get(key, getattr(source, key)) for key in ('ssh_config', 'ssl_enabled', 'ssl_config', 'config')}
        _require_readable(source.connector_definition.connector_type, **now)
        if any(now[key] != getattr(source, key) for key in ('ssl_enabled', 'ssl_config', 'config')):
            _require_honoured(source.connector_definition.connector_type, now['config'], now['ssl_enabled'], now['ssl_config'])
    before = _reached_by(source)
    moved_login.require_for_source(before, {**before, **update_data}, _decrypt_password(source.password_encrypted), password)
    
    for field, value in update_data.items():
        setattr(source, field, value)
    
    source.updated_at = datetime.now(timezone.utc)

    db.commit()
    db.refresh(source)
    db.refresh(source, attribute_names=['connector_definition'])

    record_audit(
        db,
        "source.update",
        user=current_user,
        resource_type="source",
        resource_id=str(source.source_id),
        details={"fields": list(update_data.keys())},
    )

    response = SourceResponse.from_orm(source)
    response.connector_definition_name = source.connector_definition.connector_name
    response.connector_definition_type = source.connector_definition.connector_type
    
    return response


@router.delete("/{source_id}", status_code=status.HTTP_204_NO_CONTENT)
async def delete_source(
    source_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("sources:delete")),
    rules: bool = Depends(may_set_rules),
):
    """
    Soft delete source
    
    Requires: sources:delete permission
    
    Cannot delete source if it has active connections
    """
    source = _get_source_by_id(db, source_id, current_user)
    keep_directory(db, source_id, rules)

    # Check for active connections
    stmt = select(func.count()).select_from(Connection).where(
        and_(
            Connection.source_id == source_id,
            Connection.is_deleted == False
        )
    )
    connection_count = db.execute(stmt).scalar()
    
    if connection_count > 0:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Cannot delete source with {connection_count} active connection(s)"
        )
    
    # Soft delete
    source.is_deleted = True
    source.source_name = released_name(source.source_name, source.source_id)
    source.deleted_at = datetime.now(timezone.utc)
    source.updated_at = datetime.now(timezone.utc)

    # Clean up Redis CDC stream keys for this source
    _delete_redis_cdc_keys(str(source_id))

    capture_slots.request_drop(db, source)

    db.commit()


def _delete_redis_cdc_keys(source_id: str) -> None:
    """Delete all Redis CDC stream keys belonging to a source_id."""
    import os
    log = logging.getLogger(__name__)
    try:
        import redis as _redis
        from app.config import settings
        redis_url = getattr(settings, "REDIS_URL", "redis://localhost:6379")
        r = _redis.from_url(redis_url)
        cursor = 0
        deleted = 0
        while True:
            cursor, keys = r.scan(cursor, match=f"cdc:*:{source_id}:*", count=100)
            if keys:
                r.delete(*keys)
                deleted += len(keys)
            if cursor == 0:
                break
        if deleted:
            log.info("Deleted %d Redis CDC key(s) for source_id=%s", deleted, source_id)
    except Exception as exc:
        log.warning("Could not clean Redis CDC keys for source_id=%s: %s", source_id, exc)


# ============================================================================
# Connection Testing Endpoints
# ============================================================================

@router.post("/test-tunnel", response_model=ConnectionTestResponse, dependencies=[Depends(one_of_few)])
def test_tunnel_adhoc(
    body: dict,
    current_user: User = Depends(may_connect),
):
    """
    Test an SSH tunnel connection without needing a saved source. Requires: sources:create or sources:update.
    Accepts a JSON body with a ssh_config object (tunnel_host, tunnel_port,
    tunnel_username, tunnel_auth_method, tunnel_password / tunnel_private_key,
    tunnel_passphrase, and tunnel_host_key: the key a person confirmed).
    """
    from app.utils import ssh_tunnel
    success, message, latency_ms = ssh_tunnel.check(body.get("ssh_config") or {})
    return ConnectionTestResponse(
        status="success" if success else "failure",
        message=message,
        error_details=None if success else message,
        connection_test_at=datetime.now(timezone.utc),
        latency_ms=latency_ms,
    )


@router.post("/{source_id}/test-tunnel", response_model=ConnectionTestResponse, dependencies=[Depends(one_of_few)])
def test_source_tunnel(
    source_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(may_connect),
):
    """
    Test the SSH tunnel configured on an existing source.
    """
    from app.utils import ssh_tunnel
    source = _get_source_by_id(db, source_id, current_user)
    success, message, latency_ms = ssh_tunnel.check(source.ssh_config or {})
    return ConnectionTestResponse(
        status="success" if success else "failure",
        message=message,
        error_details=None if success else message,
        connection_test_at=datetime.now(timezone.utc),
        latency_ms=latency_ms,
    )


@router.post("/{source_id}/test-connection", response_model=ConnectionTestResponse, dependencies=[Depends(one_of_few)])
def test_source_connection(
    source_id: UUID,
    test_request: Optional[ConnectionTestRequest] = None,
    db: Session = Depends(get_db),
    current_user: User = Depends(may_connect)
):
    """
    Test source database connectivity, routing through SSH tunnel if configured.

    Can optionally override connection parameters for testing without saving
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    stored = _decrypt_password(source.password_encrypted)
    given = {k: v for k, v in test_request.dict().items() if v not in (None, "", {})} if test_request else {}
    password = given.pop("password", None)
    before = _reached_by(source)
    now = {**before, "database_name": source.database_name, **given}
    moved_login.require_for_source(before, now, stored, password)

    success, message, latency_ms = _test_database_connection(
        connector_type=source.connector_definition.connector_type,
        host=now["host"],
        port=now["port"],
        database_name=now["database_name"],
        username=now["username"],
        password=password if moved_login.given(password) else stored,
        ssl_enabled=now["ssl_enabled"],
        ssl_config=now["ssl_config"] or {},
        ssh_config=now["ssh_config"] or {},
        extra_config=now["config"] or {},
    )
    
    # Update source with test results (only if testing current config)
    if not test_request:
        source.connection_test_status = "success" if success else "failure"
        source.connection_test_error = None if success else message
        source.connection_test_at = datetime.now(timezone.utc)
        _maybe_activate_source(source, db)
        db.commit()
    
    return ConnectionTestResponse(
        status="success" if success else "failure",
        message=message,
        error_details=None if success else message,
        connection_test_at=datetime.now(timezone.utc),
        latency_ms=latency_ms,
        **(capture_table_checks.after_test(source) if success and not test_request else {}),
    )


# ============================================================================
# Schema Discovery Endpoints
# ============================================================================

@router.post("/{source_id}/discover", response_model=SchemaDiscoveryResponse, dependencies=[Depends(one_of_few)])
@router.post("/{source_id}/discover-schemas", response_model=SchemaDiscoveryResponse, dependencies=[Depends(one_of_few)])
def discover_source_schemas(
    source_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(may_connect)
):
    """
    Discover available schemas and tables from source database
    
    Results are cached in the source for faster subsequent queries
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    # Discover schemas
    discovery_cache = _discover_database_schemas(
        connector_type=source.connector_definition.connector_type,
        host=source.host,
        port=source.port,
        database_name=source.database_name,
        username=source.username,
        password=_decrypt_password(source.password_encrypted),
        ssl_enabled=source.ssl_enabled,
        ssl_config=source.ssl_config or {},
        ssh_config=source.ssh_config or {},
        extra_config=source.config or {},
    )
    if discovery_cache.get("error"):  # what was found before stays
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=discovery_cache["error"])
    
    # Update source with discovery cache
    source.discovery_cache = discovery_cache
    source.last_discovery_at = datetime.now(timezone.utc)
    _maybe_activate_source(source, db)
    db.commit()
    
    # Parse discovery cache into response model
    schemas = []
    total_tables = 0
    
    for schema_data in discovery_cache.get("schemas", []):
        tables = [TableInfo(**table) for table in schema_data.get("tables", [])]
        total_tables += len(tables)
        schemas.append(SchemaInfo(
            schema_name=schema_data["schema_name"],
            tables=tables
        ))
    
    return SchemaDiscoveryResponse(
        schemas=schemas,
        total_schemas=len(schemas),
        total_tables=total_tables,
        last_discovery_at=source.last_discovery_at
    )


@router.get("/{source_id}/schemas")
async def get_source_schemas(
    source_id: UUID,
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=200),
    search: Optional[str] = Query(None, description="Filter by table name (substring match)"),
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """
    Get cached discovered schemas/tables for a source (paginated).

    A source can have thousands of tables -- returning every table's full
    column list in one response (previously unconditional here) produced a
    multi-megabyte payload that made the connection wizard hang/die on a
    large source, the same class of problem already found and fixed for
    the streams-list endpoint. Table names/columns for the CURRENT page
    only are returned; use POST /{source_id}/table-schema for full
    detail (indexes etc) on one specific table.
    """
    source = _get_source_by_id(db, source_id, current_user)

    cache = source.discovery_cache or {}
    all_tables = []
    for schema_data in cache.get("schemas", []):
        schema_name = schema_data.get("schema_name", "")
        for table in schema_data.get("tables", []):
            table_name = table.get("table_name", table.get("name", ""))
            if search and search.lower() not in table_name.lower():
                continue
            all_tables.append({
                "table_name": table_name,
                "schema_name": schema_name,
                "name": table_name,
                "primary_key": ",".join(table.get("primary_keys", [])) if table.get("primary_keys") else "",
                "cursor_field": table.get("cursor_field", ""),
                "columns": table.get("columns", []),
            })

    total = len(all_tables)
    start = (page - 1) * page_size
    page_tables = all_tables[start:start + page_size]

    return {
        "tables": page_tables,
        "total": total,
        "page": page,
        "page_size": page_size,
        "total_pages": (total + page_size - 1) // page_size if total else 0,
    }


@router.post("/{source_id}/table-schema", response_model=TableSchemaResponse, dependencies=[Depends(one_of_few)])
def get_table_schema(
    source_id: UUID,
    table_request: TableSchemaRequest,
    db: Session = Depends(get_db),
    current_user: User = Depends(may_connect)
):
    """
    Get detailed schema for a specific table including columns and indexes
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    # Get table schema
    table_schema = _get_table_schema(
        connector_type=source.connector_definition.connector_type,
        host=source.host,
        port=source.port,
        database_name=source.database_name,
        username=source.username,
        password=_decrypt_password(source.password_encrypted),
        schema_name=table_request.schema_name,
        table_name=table_request.table_name,
        ssl_enabled=source.ssl_enabled,
        ssl_config=source.ssl_config or {},
        ssh_config=source.ssh_config or {},
    )
    
    # Parse into response model
    columns = [ColumnInfo(**col) for col in table_schema["columns"]]
    
    return TableSchemaResponse(
        schema_name=table_schema["schema_name"],
        table_name=table_schema["table_name"],
        columns=columns,
        primary_keys=table_schema["primary_keys"],
        indexes=table_schema.get("indexes")
    )


# ============================================================================
# CDC Configuration Endpoints
# ============================================================================

@router.post("/{source_id}/cdc-config", response_model=CDCConfigResponse)
async def configure_cdc(
    source_id: UUID,
    cdc_config: CDCConfigRequest,
    db: Session = Depends(get_db),
    current_user: User = Depends(require_permission("sources:update"))
):
    """
    Configure CDC (Change Data Capture) for a source
    
    Requires: sources:update permission
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    # Check if connector supports CDC
    if not source.connector_definition.supports_cdc:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail=f"Connector {source.connector_definition.connector_name} does not support CDC"
        )
    
    # Update source config with CDC settings
    source.config = {**(source.config or {}), 'cdc': {
        'enabled': cdc_config.enable_cdc,
        'replication_method': cdc_config.replication_method,
        'replication_config': stored_secrets.keep_hidden(((source.config or {}).get('cdc') or {}).get('replication_config'), cdc_config.replication_config)
    }}
    source.updated_at = datetime.now(timezone.utc)
    
    db.commit()
    db.refresh(source)
    
    return CDCConfigResponse(
        enable_cdc=cdc_config.enable_cdc,
        replication_method=cdc_config.replication_method,
        replication_config=stored_secrets.shown(cdc_config.replication_config),
        cdc_status="configured",
        last_updated_at=source.updated_at
    )


@router.get("/{source_id}/cdc-config", response_model=CDCConfigResponse)
async def get_cdc_config(
    source_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user)
):
    """
    Get current CDC configuration for a source
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    cdc_config = source.config.get('cdc', {}) if source.config else {}
    
    return CDCConfigResponse(
        enable_cdc=cdc_config.get('enabled', False),
        replication_method=cdc_config.get('replication_method'),
        replication_config=stored_secrets.shown(cdc_config.get('replication_config')) or {},
        cdc_status="configured" if cdc_config.get('enabled') else "not_configured",
        last_updated_at=source.updated_at
    )


# ============================================================================
# Statistics Endpoints
# ============================================================================

@router.get("/{source_id}/stats", response_model=SourceStats)
async def get_source_stats(
    source_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user)
):
    """
    Get usage statistics for a source
    """
    source = _get_source_by_id(db, source_id, current_user)
    
    # Count total connections
    total_connections_stmt = select(func.count()).select_from(Connection).where(
        and_(
            Connection.source_id == source_id,
            Connection.is_deleted == False
        )
    )
    total_connections = db.execute(total_connections_stmt).scalar() or 0
    
    # Count active connections
    active_connections_stmt = select(func.count()).select_from(Connection).where(
        and_(
            Connection.source_id == source_id,
            Connection.status == "active",
            Connection.is_deleted == False
        )
    )
    active_connections = db.execute(active_connections_stmt).scalar() or 0
    
    connection_ids = db.execute(
        select(Connection.connection_id).where(and_(Connection.source_id == source_id, Connection.is_deleted == False))
    ).scalars().all()
    changes_applied, last_commit_at = sink_stats.totals(connection_ids)
    return SourceStats(
        source_id=source.source_id,
        source_name=source.source_name,
        total_connections=total_connections,
        active_connections=active_connections,
        changes_applied=changes_applied,
        last_commit_at=last_commit_at,
    )
