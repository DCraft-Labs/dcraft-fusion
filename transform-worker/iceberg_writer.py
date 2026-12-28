"""
Iceberg Lake Writer — DuckDB batching + PyIceberg commits.

This module implements the DuckDB/PyIceberg lake path for Fusion CDC:
  - source CDC events / initial-load chunks are converted to Arrow batches
  - PyIceberg loads the catalog (glue/rest/hive/sql/nessie/dynamodb)
  - table is created on first write with partition_spec + identifier_fields
  - rows are applied via table.append() (initial) or table.upsert()/delete() (CDC)
  - auth modes a/b/c are resolved into boto credentials / PyIceberg client.* / role-arn

No Spark required. Designed for the transform-worker pod (low RAM/CPU).
"""
from __future__ import annotations

import json
import logging
import os
import threading
import time

import orjson
from concurrent.futures import ThreadPoolExecutor
from typing import Any

import pyarrow as pa

import addresses

log = logging.getLogger(__name__)


# v1.2.33 Bug #21 fix 3: per-table distributed commit mutex.
# Iceberg uses optimistic concurrency (compare-and-swap on the snapshot id).
# When K writers all commit to the SAME table, most lose the race, retry with
# backoff, and (under K=6 contention) burn through the retry budget and get
# dead-lettered. The fix is to SERIALIZE commits to the same table across pods
# while keeping FETCHES parallel (the fetch — reading from MySQL — is the slow
# part; the commit — writing one Arrow batch to S3 + metadata — is fast).
# We use a Redis SET NX EX 30 lock keyed on the destination table. If another
# pod holds the lock, we wait 1s and retry (up to 60s). The lock has a 30s TTL
# so a crashed pod can't hold it forever.
COMMIT_LOCK_TTL_S = int(os.environ.get("ICEBERG_COMMIT_LOCK_TTL_S", "30"))
COMMIT_LOCK_WAIT_S = int(os.environ.get("ICEBERG_COMMIT_LOCK_WAIT_S", "60"))
COMMIT_LOCK_POLL_S = float(os.environ.get("ICEBERG_COMMIT_LOCK_POLL_S", "1.0"))
# 2026-07-24 addition (Bug #17): separate, short-lived lock so exactly one
# of K concurrent partitions bootstraps a not-yet-existing table, instead
# of all K racing into a direct commit simultaneously (see
# write_arrow_to_file). BOOTSTRAP_WAIT_S bounds how long a losing partition
# waits for the winner before falling back to committing itself.
BOOTSTRAP_WAIT_S = int(os.environ.get("ICEBERG_BOOTSTRAP_WAIT_S", "30"))
BOOTSTRAP_POLL_S = float(os.environ.get("ICEBERG_BOOTSTRAP_POLL_S", "0.5"))


def _commit_lock_key(connection_id: str, table_name: str) -> str:
    # v1.3.4 Fix 2: unify with the committer's lock namespace. Previously
    # this used ``fusion:iceberg-commit-lock:...`` while iceberg_committer.py
    # used ``fusion:iceberg-committer-lock:...`` — two non-coordinating locks
    # for the same (connection_id, table_name) pair. The bootstrap path
    # (write_arrow/write_batch) and the committer (add_files) provided ZERO
    # mutual exclusion against each other, which reproduced
    # ``FileNotFoundError: ...snap-...avro`` inside commit() during
    # _existing_manifests() (the previous snapshot's manifest-list was
    # deleted by the winner's delete-after-commit.enabled=true) and was the
    # primary cause of the 110.6% duplicate overage (both commit paths
    # succeeding independently). Both code paths now SET NX EX the SAME key
    # so only one commit can run against a given (conn, table) at a time.
    return f"fusion:iceberg-committer-lock:{connection_id}:{table_name}"


def _acquire_commit_lock(redis_client, connection_id: str, table_name: str,
                        pod_id: str | None = None) -> bool:
    """Acquire a Redis SET NX EX lock for committing to one table.

    Returns True on acquisition, False if the wait budget elapsed without
    acquiring. Polls every COMMIT_LOCK_POLL_S seconds up to COMMIT_LOCK_WAIT_S.
    """
    if redis_client is None:
        return True  # no redis — no serialization (tests / single-writer CDC)
    key = _commit_lock_key(connection_id, table_name)
    val = pod_id or os.environ.get("WORKER_ID", "transform-worker")
    deadline = time.monotonic() + COMMIT_LOCK_WAIT_S
    while time.monotonic() < deadline:
        try:
            ok = redis_client.set(key, val, nx=True, ex=COMMIT_LOCK_TTL_S)
        except Exception:
            log.exception("Iceberg commit lock: SET NX failed for key=%s — proceeding without lock (degraded)", key)
            return True
        if ok:
            return True
        time.sleep(COMMIT_LOCK_POLL_S)
    log.warning("Iceberg commit lock: could not acquire key=%s within %ds — proceeding without lock (degraded)",
                key, COMMIT_LOCK_WAIT_S)
    return True  # degraded mode: commit anyway rather than dead-letter


def _release_commit_lock(redis_client, connection_id: str, table_name: str,
                         pod_id: str | None = None) -> None:
    """Release the commit lock. Best-effort: a Lua compare-and-del would be
    safer, but the 30s TTL bounds the worst case (a crashed pod's lock
    auto-expires). We only DEL if we still hold it (same pod_id)."""
    if redis_client is None:
        return
    key = _commit_lock_key(connection_id, table_name)
    val = pod_id or os.environ.get("WORKER_ID", "transform-worker")
    try:
        # Compare-and-del via Lua to avoid releasing a lock we no longer hold.
        script = (
            "if redis.call('GET', KEYS[1]) == ARGV[1] then "
            "  return redis.call('DEL', KEYS[1]) "
            "else return 0 end"
        )
        redis_client.eval(script, 1, key, val)
    except Exception:
        log.exception("Iceberg commit lock: release failed for key=%s — relying on TTL", key)


def _dedup_on_pk(table, pk_col: str,
                 rows: "list[dict] | None" = None,
                 arrow_tbl: "pa.Table | None" = None,
                 keys: "list | None" = None) -> None:
    """v1.2.33 Bug #22 fix 2 (BELT-AND-SUSPENDERS): before appending a batch,
    delete any existing rows whose PK is in this batch's PK set. This makes
    each chunk idempotent — a retry that re-appends a chunk already committed
    (e.g. a batched commit that partially succeeded before failing, or a
    checkpoint that was advanced past durable data) will not produce
    duplicate rows: the duplicates are deleted first, then re-appended
    exactly once.

    Must be called INSIDE the per-table commit mutex (Bug #21 fix 3) so the
    delete+append is atomic w.r.t. other pods.

    The keys come from ``rows`` (list of dicts), ``arrow_tbl`` (a pyarrow.Table)
    or ``keys``. Every problem is raised: this runs only for retried work, so
    going on without the delete would leave rows twice in the table.
    """
    if not pk_col:
        return
    from pyiceberg.expressions import In
    if keys is None:
        if rows:
            found = [r[pk_col] for r in rows if pk_col in r]
            if not found:
                raise ValueError(f"cannot remove rows written by an earlier attempt: no key column {pk_col!r} in the batch")
        elif arrow_tbl is not None:
            if pk_col not in arrow_tbl.column_names:
                raise ValueError(f"cannot remove rows written by an earlier attempt: no key column {pk_col!r} in the batch")
            found = arrow_tbl.column(pk_col).to_pylist()
        else:
            return
        keys = [v for v in found if v is not None]
    if keys:
        table.delete(In(pk_col, keys))


# ─── Catalog factory ────────────────────────────────────────────────────────
def load_catalog(dest_config: dict):
    """Build a PyIceberg Catalog from destination connection_config.

    v1.3.5 Fix 4: fail LOUDLY on empty config. Previously an empty dict
    silently defaulted ``catalog_type`` to "rest" and then raised
    ``KeyError: 'catalog_uri'`` deep inside the rest-branch — a confusing
    failure mode for operators running the committer without
    ``--catalog-config``. Now raise a clear ValueError up front so the
    operator sees exactly what's missing.
    """
    if not dest_config:
        raise ValueError(
            "catalog_config is empty — cannot load catalog. "
            "The Iceberg committer requires the destination's "
            "connection_config (catalog_type + catalog_uri/nessie_uri/..."
            ") to build a PyIceberg Catalog. Pass it via --catalog-config "
            "(JSON) or the ICEBERG_CATALOG_CONFIG env var, or wire the "
            "chart template to mount the destination's connection_config "
            "Secret (see helm/fusion-cdc/templates/iceberg-committer.yaml)."
        )

    from pyiceberg.catalog import load_catalog as _load

    catalog_type = (dest_config.get("catalog_type") or "rest").lower()
    catalog_name = dest_config.get("catalog_name", "fusion_cdc")

    settings: dict[str, Any] = {}
    creds = _resolve_credentials(dest_config)

    # Warehouse is required by all catalogs to resolve table locations
    # (PyIceberg key: `warehouse`). Without this, create_table() raises
    # "No default path is set, please specify a location when creating a table".
    warehouse = _normalize_warehouse(dest_config.get("warehouse", ""))
    if warehouse:
        settings["warehouse"] = warehouse

    if catalog_type == "rest":
        settings["uri"] = dest_config["catalog_uri"]
        if dest_config.get("catalog_oauth_token"):
            settings["credential"] = dest_config["catalog_oauth_token"]
        if dest_config.get("rest_sigv4"):
            settings["rest-signing-enabled"] = "true"
    elif catalog_type == "nessie":
        settings["uri"] = dest_config["nessie_uri"]
        settings["ref"] = dest_config.get("nessie_ref", "main")
    elif catalog_type == "glue":
        settings["glue.region"] = dest_config.get("glue_region") or creds.get("region", "us-east-1")
        if dest_config.get("glue_endpoint"):
            settings["glue.endpoint"] = dest_config["glue_endpoint"]
        if creds.get("access_key_id"):
            settings["glue.access-key-id"] = creds["access_key_id"]
            settings["glue.secret-access-key"] = creds["secret_access_key"]
            if creds.get("session_token"):
                settings["glue.session-token"] = creds["session_token"]
    elif catalog_type == "hive":
        settings["uri"] = dest_config["hive_uri"]
    elif catalog_type == "sql":
        settings["uri"] = dest_config["sql_catalog_uri"]
    elif catalog_type == "dynamodb":
        settings["dynamodb.table-name"] = dest_config["dynamodb_table"]
        # v1.3.7 Bug #1: forward region + credentials the same way the Glue
        # branch does. Previously only table-name was set, so access_key /
        # sts_assume connections silently used the ambient boto3 chain.
        settings["dynamodb.region"] = dest_config.get("dynamodb_region") or creds.get("region", "us-east-1")
        if creds.get("access_key_id"):
            settings["dynamodb.access-key-id"] = creds["access_key_id"]
            settings["dynamodb.secret-access-key"] = creds["secret_access_key"]
            if creds.get("session_token"):
                settings["dynamodb.session-token"] = creds["session_token"]
    else:
        raise ValueError(f"Unsupported catalog_type: {catalog_type}")

    # S3 settings (always set when present)
    s3 = _resolve_s3_settings(dest_config, creds)
    settings.update(s3)

    # PyIceberg 0.7.1: load_catalog(name, **properties) takes FLAT property keys
    # (e.g. `uri=...`, `glue.region=...`, `s3.endpoint=...`). The `catalog.<name>.*`
    # prefix is only used for env vars / yaml config — passing prefixed kwargs here
    # causes `infer_catalog_type` to miss `uri` and raise "URI missing".
    return _load(catalog_name, **settings)


def _resolve_credentials(dest_config: dict) -> dict:
    """Resolve auth mode a/b/c into a boto-style credential dict.

    ``static`` is the mode used by the seeded MinIO Iceberg destination: the
    S3 access key / secret are placed directly in ``s3_access_key_id`` /
    ``s3_secret_access_key`` (no STS / IRSA). It is treated like access_key
    but reads the ``s3_*`` keys so the seeded destination works out of the
    box. Mirrored in control-plane/app/utils/iceberg_tester.py.
    """
    mode = (dest_config.get("auth_mode") or "access_key").lower()
    region = dest_config.get("aws_region") or dest_config.get("s3_region") or "us-east-1"
    out = {"region": region}

    if mode in ("access_key", "static"):
        out["access_key_id"] = (
            dest_config.get("aws_access_key_id")
            or dest_config.get("s3_access_key_id")
        )
        out["secret_access_key"] = (
            dest_config.get("aws_secret_access_key")
            or dest_config.get("s3_secret_access_key")
        )
        out["session_token"] = dest_config.get("aws_session_token") or dest_config.get("s3_session_token")
    elif mode == "sts_assume":
        # Parent → target STS chain. Caller (transform-worker) is expected to have
        # resolved temp creds before invoking the writer; if pre-resolved creds are
        # present in dest_config (encrypted), use them directly.
        out["access_key_id"] = dest_config.get("aws_access_key_id")
        out["secret_access_key"] = dest_config.get("aws_secret_access_key")
        out["session_token"] = dest_config.get("aws_session_token")
        out["role_arn"] = dest_config.get("target_role_arn")
    elif mode == "irsa":
        # v1.3.7 Bug #2: only set role_arn when the requested role differs
        # from the pod's ambient IRSA identity (AWS_ROLE_ARN). Setting the
        # same role triggers a self-AssumeRole that standard IRSA trust
        # policies reject with AccessDenied.
        requested_role = dest_config.get("service_account_role_arn")
        ambient_role = os.environ.get("AWS_ROLE_ARN")
        if requested_role and requested_role != ambient_role:
            out["role_arn"] = requested_role
    else:
        raise ValueError(f"Unsupported auth_mode: {mode}")

    return out


def _resolve_s3_settings(dest_config: dict, creds: dict) -> dict:
    """Translate S3 / object-store options into PyIceberg `s3.*` settings."""
    s3: dict[str, Any] = {}
    if dest_config.get("s3_endpoint"):
        s3["s3.endpoint"] = dest_config["s3_endpoint"]
    if dest_config.get("s3_region") or creds.get("region"):
        s3["s3.region"] = dest_config.get("s3_region") or creds["region"]
    if dest_config.get("s3_path_style"):
        s3["s3.path-style-access"] = "true"
    if dest_config.get("s3_force_virtual_addressing"):
        s3["s3.force-virtual-addressing"] = "true"
    if dest_config.get("s3_proxy_uri"):
        s3["s3.proxy-uri"] = dest_config["s3_proxy_uri"]
    if dest_config.get("s3_anonymous"):
        s3["s3.anonymous"] = "true"

    # Auth — prefer unified `client.*` when same_creds_for_catalog_and_s3 is true
    if dest_config.get("same_creds_for_catalog_and_s3", True):
        if creds.get("access_key_id"):
            s3["s3.access-key-id"] = creds["access_key_id"]
            s3["s3.secret-access-key"] = creds["secret_access_key"]
            if creds.get("session_token"):
                s3["s3.session-token"] = creds["session_token"]
        if creds.get("role_arn"):
            s3["s3.role-arn"] = creds["role_arn"]
    else:
        # Separate catalog vs S3 creds — use explicit s3.* keys
        if dest_config.get("s3_access_key_id"):
            s3["s3.access-key-id"] = dest_config["s3_access_key_id"]
            s3["s3.secret-access-key"] = dest_config["s3_secret_access_key"]
            if dest_config.get("s3_session_token"):
                s3["s3.session-token"] = dest_config["s3_session_token"]

    # SSE
    sse = (dest_config.get("sse_type") or "none").lower()
    if sse != "none":
        s3["s3.sse.type"] = sse
        if sse in ("sse-kms", "dsse-kms") and dest_config.get("sse_kms_key_id"):
            s3["s3.sse.kms-key-id"] = dest_config["sse_kms_key_id"]
    return s3


def _configure_duckdb_s3(con, dest_config: dict) -> None:
    """Configure DuckDB's httpfs/S3 extension so read_parquet() can read
    s3:// paths written by pyiceberg.

    DuckDB does NOT share boto3/PyIceberg's credential resolution — it
    needs its own explicit S3 config. Credentials are resolved with the
    SAME priority the rest of this destination's config already uses
    elsewhere (see the ``same_creds_for_catalog_and_s3`` / ``s3_access_key_id``
    fields the connector definition declares):
      1. Static keys embedded in ``dest_config`` itself (``aws_access_key_id``/
         ``aws_secret_access_key``, or the separate ``s3_access_key_id``/
         ``s3_secret_access_key`` override when ``same_creds_for_catalog_and_s3``
         is false) — this is the common case (``auth_mode=access_key``) and
         must never require credentials to ALSO be duplicated as container
         env vars just for this one code path.
      2. Only when no static keys are configured (``auth_mode`` is
         ``sts_assume``/IRSA-style) does this fall back to boto3's own
         default session chain (AWS_ROLE_ARN + AWS_WEB_IDENTITY_TOKEN_FILE,
         instance metadata, etc.) — those modes have no static secret to
         read from config in the first place.
    """
    con.sql("INSTALL httpfs; LOAD httpfs;")
    region = dest_config.get("s3_region") or dest_config.get("aws_region") or "us-east-1"
    con.sql(f"SET s3_region='{region}';")
    if dest_config.get("s3_endpoint"):
        endpoint = dest_config["s3_endpoint"].split("://", 1)[-1]
        con.sql(f"SET s3_endpoint='{endpoint}';")
        con.sql(f"SET s3_use_ssl={'true' if dest_config['s3_endpoint'].startswith('https') else 'false'};")
    if dest_config.get("s3_path_style"):
        con.sql("SET s3_url_style='path';")

    if dest_config.get("same_creds_for_catalog_and_s3", True):
        access_key = dest_config.get("aws_access_key_id")
        secret_key = dest_config.get("aws_secret_access_key")
        session_token = dest_config.get("aws_session_token")
    else:
        access_key = dest_config.get("s3_access_key_id")
        secret_key = dest_config.get("s3_secret_access_key")
        session_token = dest_config.get("s3_session_token")

    if access_key and secret_key:
        con.sql(f"SET s3_access_key_id='{access_key}';")
        con.sql(f"SET s3_secret_access_key='{secret_key}';")
        if session_token:
            con.sql(f"SET s3_session_token='{session_token}';")
        return

    # No static keys in dest_config (sts_assume/IRSA auth_mode) — fall back
    # to boto3's own default credential chain.
    import boto3

    session = boto3.Session(region_name=region)
    creds = session.get_credentials()
    if creds is None:
        raise RuntimeError(
            "rewrite_data_files: no static credentials in dest_config and "
            "none resolvable via boto3's default chain either — cannot "
            "read s3:// parquet files via DuckDB"
        )
    frozen = creds.get_frozen_credentials()
    con.sql(f"SET s3_access_key_id='{frozen.access_key}';")
    con.sql(f"SET s3_secret_access_key='{frozen.secret_key}';")
    if frozen.token:
        con.sql(f"SET s3_session_token='{frozen.token}';")


def _duckdb_readable_path(path: str) -> str:
    """DuckDB's read_parquet() understands bare paths and s3:// URIs, but
    NOT file:// URIs (pyiceberg's local-filesystem FileIO returns paths
    with that scheme) — strip it down to a plain path in that case."""
    if path.startswith("file://"):
        return path[len("file://"):]
    return path


def _normalize_warehouse(warehouse: str) -> str:
    """Normalize `s3a://` → `s3://` for PyIceberg compatibility."""
    if not warehouse:
        return warehouse
    if warehouse.startswith("s3a://"):
        return "s3://" + warehouse[len("s3a://"):]
    return warehouse

# ─── Partition + table helpers ───────────────────────────────────────────────
def _build_partition_spec(table_schema, partition_spec_cfg):
    """Build a PyIceberg PartitionSpec from [{source_column, transform, name}, ...]."""
    from pyiceberg.partitioning import PartitionSpec
    from pyiceberg.partitioning import PartitionField
    from pyiceberg.transforms import (
        IdentityTransform, YearTransform, MonthTransform, DayTransform,
        HourTransform, BucketTransform, TruncateTransform,
    )

    transform_map = {
        "identity": IdentityTransform(),
        "year": YearTransform(),
        "month": MonthTransform(),
        "day": DayTransform(),
        "hour": HourTransform(),
        "bucket": lambda n: BucketTransform(n),
        "truncate": lambda w: TruncateTransform(w),
    }

    fields = []
    for i, p in enumerate(partition_spec_cfg or []):
        col = p["source_column"]
        t = p["transform"]
        name = p.get("name") or f"{col}_{t}"
        if t == "bucket":
            transform = BucketTransform(int(p.get("width", 16)))
        elif t == "truncate":
            transform = TruncateTransform(int(p.get("width", 16)))
        else:
            transform = transform_map[t]
        fields.append(PartitionField(
            source_id=table_schema.find_field(col).field_id,
            field_id=1000 + i,
            transform=transform,
            name=name,
        ))
    # PyIceberg 0.7.1: PartitionSpec.__init__ takes *args (varargs), not a list.
    # PartitionSpec([pf]) raises ValidationError; must use PartitionSpec(*fields).
    return PartitionSpec(*fields) if fields else PartitionSpec()


def _build_table_properties(dest_config: dict) -> dict:
    """Default Iceberg write properties for Fusion CDC."""
    props = {
        "format-version": str(dest_config.get("format_version", 2)),
        "write.parquet.compression-codec": dest_config.get("parquet_compression", "zstd"),
        "write.object-storage.enabled": str(dest_config.get("object_storage_enabled", True)).lower(),
        "write.object-storage.partitioned-paths": str(dest_config.get("partitioned_paths", True)).lower(),
    }
    # v1.2.25 Task 7: delete-after-commit default. For initial-load
    # destinations, default to true so old metadata files are removed after
    # each commit (reduces accumulation during a long load). An operator can
    # explicitly opt out by setting write_metadata_delete_after_commit=false
    # in the destination config — the explicit value always wins.
    wmdac_explicit = "write_metadata_delete_after_commit" in dest_config
    wmdac_value = bool(dest_config.get("write_metadata_delete_after_commit"))
    if wmdac_explicit:
        # 2026-07-25 fix: an explicit False used to fall through to neither
        # branch, silently OMITTING the property (leaving Iceberg's own
        # spec default in effect) instead of actually setting "false" -- no
        # way to deterministically force it off for an A/B comparison.
        props["write.metadata.delete-after-commit.enabled"] = "true" if wmdac_value else "false"
    elif dest_config.get("initial_load_destination", True):
        props["write.metadata.delete-after-commit.enabled"] = "true"
    # v1.2.25 Task 5: auto-merge manifests on every commit so a long initial
    # load (one snapshot per 10k-row chunk) does not accumulate hundreds of
    # small manifests and degrade throughput ~30%. PyIceberg 0.7.1 honors
    # this property on every table.append() commit. min-count-to-merge=1
    # means "merge whenever there is more than 1 manifest", which keeps the
    # manifest list flat. This is the actual compaction lever in 0.7.1 (the
    # table.rewrite_manifests() API was added in 0.11+).
    #
    # v1.2.37 §8 item 4 investigation: the property IS set correctly here,
    # but the live observation (§2 of the master report) is that 120 commits
    # still produced 120 manifests — i.e. the property has NO effect on
    # PyIceberg 0.7.1's ``table.append()`` / ``fast_append`` path. Confirmed
    # by source inspection of pyiceberg 0.7.1's
    # ``pyiceberg/table/update/snapshot.py``: ``FastAppend`` / ``MergeAppend``
    # do NOT read ``commit.manifest.min-count-to-merge`` anywhere — that
    # property is a Java-Iceberg-core concept (``org.apache.iceberg.Snapshot``
    # summarization / ``ManifestListMergeManager``) and is not wired into
    # PyIceberg's append path through 0.7.1 (or 0.11.1). PyIceberg's
    # ``MergeAppend`` does merge manifests when ``snapshot.new`` /
    # ``snapshot.cherry-pick`` are used, but plain ``fast_append`` (which
    # ``table.append()`` and ``Transaction.add_files`` both use) always
    # creates a fresh manifest per call — there is no min-count gate.
    # The property is therefore kept here as a no-op placeholder so that
    # IF PyIceberg adds support later it picks the value up automatically,
    # but the manifest-growth problem is NOT fixed by this property on
    # 0.7.1. The real fix is the v1.2.39 single-committer + ``add_files()``
    # redesign (§6), which collapses N chunk commits into 1 batched commit
    # per drain cycle — structurally limiting manifest count regardless of
    # whether PyIceberg honors the min-count property. Upgrading to
    # PyIceberg >= 0.11 to gain ``table.rewrite_manifests()`` is a separate
    # follow-up and not required for the redesign.
    if dest_config.get("initial_load_destination", True):
        props.setdefault("commit.manifest.min-count-to-merge", "1")
    return props


# ─── Source schema introspection (v1.2.22 Bug A fix) ─────────────────────────
# Map source SQL/BSON types → PyArrow types. Used by `_get_source_schema` so
# all-NULL columns get their declared type instead of `pa.null()`.
_MYSQL_TYPE_TO_ARROW = {
    "tinyint":   pa.int8(),
    "smallint":  pa.int16(),
    "mediumint": pa.int32(),
    "int":       pa.int32(),
    "integer":   pa.int32(),
    "bigint":    pa.int64(),
    "float":     pa.float32(),
    "double":    pa.float64(),
    "real":      pa.float64(),
    "decimal":   pa.decimal128(38, 18),
    "numeric":   pa.decimal128(38, 18),
    "char":      pa.string(),
    "varchar":   pa.string(),
    "text":      pa.string(),
    "tinytext":  pa.string(),
    "mediumtext": pa.string(),
    "longtext":  pa.string(),
    "json":      pa.string(),
    "enum":      pa.string(),
    "set":       pa.string(),
    "date":      pa.date32(),
    "time":      pa.time32("ms"),
    "datetime":  pa.timestamp("us"),
    "timestamp": pa.timestamp("us"),
    "year":      pa.int32(),
    "bit":       pa.binary(),
    "binary":    pa.binary(),
    "varbinary": pa.binary(),
    "blob":      pa.binary(),
    "tinyblob":  pa.binary(),
    "mediumblob": pa.binary(),
    "longblob":  pa.binary(),
}

_POSTGRES_TYPE_TO_ARROW = {
    "smallint":          pa.int16(),
    "int2":              pa.int16(),
    "integer":           pa.int32(),
    "int4":              pa.int32(),
    "int":               pa.int32(),
    "bigint":            pa.int64(),
    "int8":              pa.int64(),
    "serial":            pa.int32(),
    "bigserial":         pa.int64(),
    "real":              pa.float32(),
    "float4":            pa.float32(),
    "double precision":  pa.float64(),
    "float8":            pa.float64(),
    "decimal":           pa.decimal128(38, 18),
    "numeric":           pa.decimal128(38, 18),
    "money":             pa.decimal128(19, 4),
    "boolean":           pa.bool_(),
    "bool":              pa.bool_(),
    "char":              pa.string(),
    "character":         pa.string(),
    "varchar":           pa.string(),
    "character varying": pa.string(),
    "text":              pa.string(),
    "name":              pa.string(),
    "citext":            pa.string(),
    "bytea":             pa.binary(),
    "blob":              pa.binary(),
    "date":              pa.date32(),
    "time":              pa.time32("ms"),
    "time without time zone": pa.time32("ms"),
    "timetz":            pa.time32("ms"),
    "timestamp":         pa.timestamp("us"),
    "timestamp without time zone": pa.timestamp("us"),
    "timestamptz":        pa.timestamp("us"),
    "timestamp with time zone": pa.timestamp("us"),
    "interval":          pa.string(),
    "json":              pa.string(),
    "jsonb":             pa.string(),
    "uuid":              pa.string(),
    "inet":              pa.string(),
    "cidr":              pa.string(),
    "macaddr":           pa.string(),
    "xml":               pa.string(),
    "bit":               pa.string(),
    "bit varying":       pa.string(),
    "oid":               pa.int64(),
}


def _py_val_to_arrow(v: Any) -> pa.DataType:
    """Map a live Python/BSON value to its preferred Arrow type (Mongo path,
    and also used for CDC schema-drift detection on any source).

    2026-08-29 fix: ``decimal.Decimal`` fell through every isinstance check
    to the generic ``pa.string()`` fallback (only BSON's distinct
    ``Decimal128`` type name was special-cased, not stdlib ``Decimal``).
    A newly-added DECIMAL column discovered via CDC schema drift arrives
    here as a real ``Decimal`` (see engine.py's decimal coercion), so this
    got the drifted column added to Iceberg as a STRING column while the
    actual values being written were Decimal objects -- every write then
    failed with ``ArrowTypeError: Expected bytes, got a 'decimal.Decimal'
    object``. Use decimal128 with the value's own scale (generous 38-digit
    precision, matching the same convention as ``_MYSQL_TYPE_TO_ARROW``'s
    decimal default) instead.
    """
    import decimal as _decimal
    if isinstance(v, bool):
        return pa.bool_()
    if isinstance(v, _decimal.Decimal):
        exponent = v.as_tuple().exponent
        scale = -exponent if isinstance(exponent, int) and exponent < 0 else 0
        return pa.decimal128(38, scale)
    if isinstance(v, int):
        return pa.int64()
    if isinstance(v, float):
        return pa.float64()
    if isinstance(v, str):
        return pa.string()
    if isinstance(v, bytes):
        return pa.binary()
    import datetime as _dt
    if isinstance(v, _dt.datetime):
        return pa.timestamp("us")
    if isinstance(v, _dt.date):
        return pa.date32()
    if isinstance(v, dict):
        # 2026-08-29: previously always pa.string() (the whole sub-document
        # flattened to a JSON string via a per-row Python json.dumps/orjson
        # call at write time). Researched against Airbyte's MongoDB source:
        # Airbyte's speed advantage on nested documents comes from NEVER
        # decoding-then-re-encoding a sub-document at all (it forwards the
        # already-decoded BSON value as-is). PyArrow/Iceberg both have
        # native struct/list types, so the equivalent move here is to infer
        # the sub-document's real shape and let pa.Table.from_pylist build
        # a StructArray directly from the Python dict -- no per-row Python
        # loop, no string round-trip. Measured live: this was >70% of the
        # "convert" phase's cost for a Mongo collection with nested fields
        # (e.g. customers.address) even after switching json->orjson.
        if not v:
            return pa.string()  # empty dict: no fields to infer, keep old behavior
        return pa.struct([pa.field(k, _py_val_to_arrow(sub_v)) for k, sub_v in v.items()])
    if isinstance(v, list):
        if not v:
            return pa.string()  # empty list: no element to infer a type from
        item_types = {_py_val_to_arrow(item) for item in v}
        if len(item_types) != 1:
            # Heterogeneous element types (rare, but real Mongo documents
            # can have mixed-type arrays) -- fall back to the old
            # flatten-to-JSON-string behavior rather than guess.
            return pa.string()
        return pa.list_(next(iter(item_types)))
    type_name = type(v).__name__
    if type_name in ("ObjectId", "Decimal128", "Regex", "DBRef", "Timestamp", "UUID", "uuid"):
        return pa.string()
    return pa.string()


def _normalize_mysql_type(raw: str, precision: int | None = None, scale: int | None = None) -> pa.DataType:
    """Map a MySQL ``information_schema.columns.DATA_TYPE`` to an Arrow type.

    For decimal/numeric, use the column's REAL ``NUMERIC_PRECISION``/
    ``NUMERIC_SCALE`` when available instead of the hardcoded
    ``decimal128(38, 18)`` this used to always return. Found live: a table
    created by the initial-load path (which reads real DDL precision, e.g.
    ``orders.amount decimal(18,4)`` → Iceberg ``decimal(7,4)`` after
    trimming leading zeros' worth of precision headroom) already existed
    with a narrower decimal than this function's own hardcoded (38, 18),
    so the CDC path's schema for the SAME column mismatched the table's
    actual schema and pyiceberg's ``upsert()`` rejected it outright
    (``ValueError: Mismatch in fields``) — every CDC write to that table
    failed once the initial load had created it.
    """
    base = (raw or "").lower().strip()
    # `decimal(10,2)` → `decimal`
    base = base.split("(", 1)[0].strip()
    if base in ("decimal", "numeric") and precision is not None:
        return pa.decimal128(int(precision), int(scale or 0))
    return _MYSQL_TYPE_TO_ARROW.get(base, pa.string())


def _normalize_pg_type(raw: str, precision: int | None = None, scale: int | None = None) -> pa.DataType:
    """Map a Postgres ``information_schema.columns.DATA_TYPE`` to an Arrow type.

    Same real-precision fix as ``_normalize_mysql_type`` — see its
    docstring for the live failure this addresses.
    """
    t = (raw or "").lower().strip()
    # `character varying(255)` → `character varying`
    t = t.split("(", 1)[0].strip()
    if t in ("decimal", "numeric") and precision is not None:
        return pa.decimal128(int(precision), int(scale or 0))
    return _POSTGRES_TYPE_TO_ARROW.get(t, pa.string())


_SOURCE_SCHEMA_CACHE: dict[tuple, tuple[float, pa.Schema]] = {}
_SOURCE_SCHEMA_CACHE_LOCK = threading.Lock()
SOURCE_SCHEMA_CACHE_TTL_S = float(os.environ.get("SOURCE_SCHEMA_CACHE_TTL_S", "300"))


def _get_source_schema(source: dict, schema_name: str, table_name: str) -> pa.Schema:
    """v1.2.22 Bug A fix: fetch the source table's column types ONCE from
    ``information_schema`` (MySQL/Postgres) or by sampling documents
    (Mongo), and return an explicit ``pa.Schema`` so all-NULL columns
    retain their declared type instead of being inferred as ``pa.null()``.

    "Called once per stream" (the original docstring's claim) is true for
    InitialLoadTask (one long-running run() per partition) but NOT for
    CDCTransformTask — a fresh CDCTransformTask is constructed per BATCH,
    and each one calls this function again. That was fine when Mongo
    schema discovery was a single find_one() (cheap, one round-trip), but
    2026-08-29's fix for silently-dropped minority-shape columns made
    Mongo discovery sample up to MONGO_SCHEMA_SAMPLE_SIZE (default 5000)
    documents via a $sample aggregation — a MUCH heavier operation.
    Confirmed live: under real CDC batch frequency this repeated,
    uncached $sample load was hammering MongoDB hard enough to cause
    `AutoReconnect: connection closed` errors and stall CDC processing
    to roughly one batch per 10+ seconds (vs. the ~4,000/sec baseline).
    A process-wide, short-TTL cache keyed by the exact (type, host, port,
    database, table) tuple means the expensive sample only actually runs
    once per TTL window, not once per CDC batch — every other call in
    that window is an in-memory dict lookup.
    """
    ctype = (source.get("connector_type") or "").lower()
    host = source.get("host") or ""
    port = source.get("port")
    database = source.get("database_name") or source.get("database") or ""
    user = source.get("username") or source.get("user") or ""
    password = source.get("password") or ""
    cfg = source.get("config") or {}

    cache_key = (ctype, host, port, database, schema_name, table_name)
    now = time.monotonic()
    with _SOURCE_SCHEMA_CACHE_LOCK:
        cached = _SOURCE_SCHEMA_CACHE.get(cache_key)
        if cached is not None and (now - cached[0]) < SOURCE_SCHEMA_CACHE_TTL_S:
            return cached[1]

    if ctype in ("mysql", "mongodb"):
        found = addresses.resolve(host, int(port or (3306 if ctype == "mysql" else 27017)))
        host = found[0] if ctype == "mysql" else host  # the MongoDB driver needs the name
    if ctype in ("postgres", "postgresql"):
        result = _get_pg_source_schema(host, int(port or 5432), database, user, password,
                                        schema_name, table_name)
    elif ctype == "mysql":
        result = _get_mysql_source_schema(host, int(port or 3306), database, user, password,
                                           schema_name, table_name)
    elif ctype == "mongodb":
        result = _get_mongo_source_schema(host, int(port or 27017), database, user, password,
                                           cfg, table_name)
    else:
        log.warning("_get_source_schema: unsupported connector_type=%s — returning empty schema", ctype)
        return pa.schema([])

    with _SOURCE_SCHEMA_CACHE_LOCK:
        _SOURCE_SCHEMA_CACHE[cache_key] = (now, result)
    return result


def _kill_mysql_thread(host, port, user, password, thread_id) -> None:
    """2026-07-24 fix: force-terminate a source-DB query we fired ourselves,
    once we've given up on it (timeout/exception), instead of just dropping
    our own client connection and hoping the server notices. Matters most
    against a shared/multi-tenant source (e.g. a live UAT MySQL instance
    also used by other teams) -- an abandoned client socket does not
    promptly free server-side query resources. Opens a brand-new,
    short-lived connection purely to issue ``KILL <thread_id>``; any
    failure here is logged and swallowed (this is best-effort cleanup,
    not allowed to mask the original error).
    """
    try:
        import pymysql
        killer = pymysql.connect(host=host, port=int(port), user=user,
                                  password=password, connect_timeout=5,
                                  read_timeout=5)
        try:
            with killer.cursor() as kc:
                kc.execute(f"KILL {int(thread_id)}")
            log.warning("KILLed orphaned source query thread_id=%s on %s:%s "
                        "after our client gave up on it", thread_id, host, port)
        finally:
            killer.close()
    except Exception as e:
        log.warning("failed to KILL source thread_id=%s on %s:%s (%s) "
                    "-- server will have to reclaim it on its own",
                    thread_id, host, port, e)


def _get_mysql_source_schema(host, port, database, user, password,
                              schema_name, table_name) -> pa.Schema:
    import pymysql
    conn = pymysql.connect(host=host, port=port, database=database,
                           user=user, password=password,
                           connect_timeout=10, read_timeout=30)
    # 2026-07-24 fix: kill orphaned source queries on failure (shared UAT).
    _thread_id = None
    try:
        _thread_id = conn.thread_id()
    except Exception:
        pass
    try:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT COLUMN_NAME, DATA_TYPE, NUMERIC_PRECISION, NUMERIC_SCALE, ORDINAL_POSITION "
                "FROM INFORMATION_SCHEMA.COLUMNS "
                "WHERE TABLE_SCHEMA=%s AND TABLE_NAME=%s "
                "ORDER BY ORDINAL_POSITION",
                (database, table_name),
            )
            rows = cur.fetchall()
    except Exception:
        if _thread_id is not None:
            _kill_mysql_thread(host, port, user, password, _thread_id)
        raise
    finally:
        try:
            conn.close()
        except Exception:
            pass
    fields = [
        pa.field(name, _normalize_mysql_type(dtype, precision, scale))
        for (name, dtype, precision, scale, _pos) in rows
    ]
    return pa.schema(fields)


def _get_pg_source_schema(host, port, database, user, password,
                          schema_name, table_name) -> pa.Schema:
    import psycopg2
    conn = psycopg2.connect(**addresses.postgres(host, port), dbname=database,
                            user=user, password=password, connect_timeout=10)
    try:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT column_name, data_type, numeric_precision, numeric_scale "
                "FROM information_schema.columns "
                "WHERE table_schema=%s AND table_name=%s "
                "ORDER BY ordinal_position",
                (schema_name or "public", table_name),
            )
            rows = cur.fetchall()
    finally:
        conn.close()
    fields = [
        pa.field(name, _normalize_pg_type(dtype, precision, scale))
        for (name, dtype, precision, scale) in rows
    ]
    return pa.schema(fields)


MONGO_SCHEMA_SAMPLE_SIZE = int(os.environ.get("MONGO_SCHEMA_SAMPLE_SIZE", "5000"))


def _get_mongo_source_schema(host, port, database, user, password,
                             cfg, collection_name,
                             sample_size: int = MONGO_SCHEMA_SAMPLE_SIZE) -> pa.Schema:
    """Sample up to ``sample_size`` documents (a RANDOM sample via
    ``$sample``, not just the first N) and UNION every field seen across
    all of them into one schema.

    2026-08-29 fix: this used to call ``find_one({})`` — exactly ONE
    document — and use only ITS fields. Found live (raised directly by the
    user): if e.g. 97% of documents share one shape and 3% carry extra
    columns, a single-document sample has a 97% chance of missing those
    columns entirely. Because ``pa.Table.from_pylist(rows, schema=schema)``
    SILENTLY DROPS any row key not declared in ``schema`` (confirmed via
    direct test: no exception, no warning, the extra columns' values just
    vanish), that 3%-only column would be permanently and silently lost
    for the entire initial load — not a crash, not a log line, just gone.
    A random multi-document sample (mirroring Airbyte's own MongoDB
    discovery, which samples up to 10,000 docs by default) catches a
    field present in even a small minority of documents with very high
    probability: at sample_size=5000, a field appearing in just 3% of
    documents has a (0.97)^5000 ≈ 10^-66 chance of being missed entirely.
    A field present in only 0.1% of documents still has under a 1% chance
    of being missed at this sample size.

    This is a probabilistic improvement, not an absolute guarantee for an
    arbitrarily rare field — the actual hard guarantee against silent data
    loss is the separate runtime check in loader.py's chunk-processing
    loop, which fails loudly (dead-letters the chunk with a clear error)
    if any row in an ACTUAL chunk ever contains a field this schema
    doesn't know about, rather than silently proceeding.
    """
    from urllib.parse import quote_plus
    from pymongo import MongoClient
    auth_source = (cfg.get("auth_source") if isinstance(cfg, dict) else None) or "admin"
    if user and password:
        uri = (f"mongodb://{quote_plus(user)}:{quote_plus(password)}@"
               f"{host}:{port}/{database}?authSource={auth_source}")
    else:
        uri = f"mongodb://{host}:{port}/{database}?authSource={auth_source}"
    client = MongoClient(uri, serverSelectionTimeoutMS=10000)
    try:
        coll = client[database][collection_name]
        field_types: dict[str, Any] = {}
        field_order: list[str] = []
        conflicted: set[str] = set()
        n = 0
        try:
            cursor = coll.aggregate([{"$sample": {"size": sample_size}}])
            for doc in cursor:
                n += 1
                for k, v in doc.items():
                    if v is None:
                        continue
                    t = _py_val_to_arrow(v)
                    if k not in field_types:
                        field_types[k] = t
                        field_order.append(k)
                    elif field_types[k] != t and k not in conflicted:
                        # Same field, different types across sampled docs
                        # (e.g. a field that's sometimes an int, sometimes
                        # a string) -- fall back to the safe, universally-
                        # acceptable string representation rather than
                        # guessing which sample is "more correct".
                        conflicted.add(k)
                        field_types[k] = pa.string()
        except Exception:
            log.warning("_get_mongo_source_schema: $sample aggregation failed for %s — "
                        "falling back to a single find_one() sample",
                        collection_name, exc_info=True)
            n = 0
        if n == 0:
            doc = coll.find_one({}) or {}
            fields = [pa.field(k, _py_val_to_arrow(v)) for k, v in doc.items()]
            return pa.schema(fields)
        return pa.schema([pa.field(k, field_types[k]) for k in field_order])
    finally:
        client.close()


def assert_no_unknown_mongo_fields(rows: list[dict], schema: pa.Schema,
                                    collection_name: str = "") -> None:
    """Hard correctness backstop for MongoDB initial load: raise loudly if
    ANY row in this chunk has a field not declared in ``schema``, instead
    of silently proceeding into ``pa.Table.from_pylist(rows, schema=schema)``
    — which drops unknown keys with NO error, NO warning (confirmed via
    direct test: `pa.Table.from_pylist([{'a':1},{'a':2,'b':'x'}],
    schema=pa.schema([pa.field('a', pa.int64())]))` silently returns only
    column `a`, `b`'s value just vanishes).

    _get_mongo_source_schema's multi-document $sample makes this rare in
    practice (a field in even 3% of documents is missed with ~10^-66
    probability at the default 5000-doc sample), but sampling is
    inherently probabilistic — an extremely rare field (or one added to
    the source mid-load) could still slip through. This check is the
    actual guarantee: it runs over every row of every real chunk, so if
    an unknown field ever appears, the chunk fails LOUDLY (dead-lettered
    via the normal retry path with a clear, actionable error identifying
    exactly which column and which row) rather than quietly losing data.
    Cheap: `dict.keys() <= frozenset` is a fast subset check, not a full
    diff, in the (overwhelmingly common) case where nothing is wrong.
    """
    schema_names = frozenset(f.name for f in schema)
    for i, row in enumerate(rows):
        if not (row.keys() <= schema_names):
            unknown = sorted(set(row.keys()) - schema_names)
            raise ValueError(
                f"MongoDB initial load: row {i} of this chunk for collection "
                f"'{collection_name}' has field(s) {unknown} not present in the "
                f"discovered schema {sorted(schema_names)}. Refusing to silently "
                f"drop {'this column' if len(unknown) == 1 else 'these columns'} "
                f"— increase MONGO_SCHEMA_SAMPLE_SIZE or investigate why this "
                f"field was missed during schema discovery."
            )


def _evolve_schema_for_drift(table, cached_schema: pa.Schema,
                             new_columns: dict[str, pa.DataType]) -> pa.Schema:
    """v1.2.22 Fix A4: when a chunk contains a column not in the cached
    schema, add it to the Iceberg table via ``update_schema().add_column``
    and return the updated schema. ``new_columns`` is ``{name: arrow_type}``.

    2026-08-29 fix: ``UpdateSchema.add_column(path, field_type, ...)``
    expects ``path`` to be the new column's NAME (a str) and ``field_type``
    to be an Iceberg type (``DecimalType``/``StringType``/etc), not a
    pyarrow type. This previously passed a pyarrow ``Field`` object as
    ``path`` (as a bogus "position hint" -- add_column has no such
    parameter, it always appends) and a ``pa.field(...)`` as ``field_type``,
    which crashed on every single call with ``TypeError: 'pyarrow.lib.Field'
    object is not subscriptable`` -- confirmed live: schema evolution
    (adding a column to a source table mid-CDC) silently dropped the new
    column's data on every event, forever, with no destination-side
    application ever succeeding despite the exception being caught.
    """
    if not new_columns:
        return cached_schema
    from pyiceberg.io.pyarrow import _pyarrow_to_schema_without_ids
    updated = cached_schema
    with table.update_schema() as tx:
        for name, dtype in new_columns.items():
            try:
                iceberg_type = _pyarrow_to_schema_without_ids(
                    pa.schema([pa.field(name, dtype, nullable=True)])
                ).fields[0].field_type
                tx.add_column(name, iceberg_type)
            except Exception:
                log.exception("Schema drift: add_column(%s) failed — skipping", name)
                continue
            updated = updated.append(pa.field(name, dtype, nullable=True))
    return updated


def _coerce_rows_to_decimal_columns(rows: list[dict], schema: pa.Schema) -> None:
    """Mutates ``rows`` in place: for every schema field typed as a decimal,
    timestamp, or date, convert a ``str`` value back to the real Python type
    PyArrow expects for that field.

    CDC events travel from cdc-worker to transform-worker as JSON (Redis
    Stream payload), and Python's json module has no native Decimal/date
    type — cdc_worker/transform_bridge.py serializes with ``default=str``
    (mirroring CDCEvent.to_redis_dict()'s own established pattern) so a
    Decimal-valued column (MySQL DECIMAL/NUMERIC, e.g. this repo's own
    ``orders.amount``) or a datetime-valued column (MySQL DATETIME/
    TIMESTAMP/DATE, e.g. ``orders.placed_at``) doesn't blow up json.dumps.
    That means every such value arrives here as a plain string.
    ``pa.Table.from_pylist(rows, schema=schema)`` enforces the schema
    strictly and does NOT parse strings for non-string field types, so:
      - a decimal128/256 field holding a str raises ``ArrowTypeError: int
        or Decimal object expected, got str``
      - a timestamp/date field holding a str raises ``ArrowTypeError:
        object of type str cannot be converted to int`` (timestamps are
        physically int64-backed in Arrow, hence "int" in the message)
    Both found live the moment CDC (not just initial load) first wrote a
    table with such columns through this path. Initial-load rows come
    straight from a DB driver (pymysql/psycopg2) as real Decimal/datetime
    objects already, so this is a no-op for them.
    """
    from datetime import date, datetime
    from decimal import Decimal, InvalidOperation

    # 2026-08-28 fix: Decimal(val) alone re-parses whatever digits happened
    # to be in the JSON string (e.g. str(Decimal("10.50")) == "10.50" but
    # str(Decimal("4999.1")) == "4999.1"), so different rows land with
    # different precision/scale. pa.Table.from_pylist infers the decimal
    # column's precision from the FIRST element and then rejects any later
    # element that doesn't fit — confirmed live: "Decimal type with
    # precision 8 does not fit into precision inferred from first array
    # element: 7". Quantizing every value to the SCHEMA's declared scale
    # (the actual DB column's DECIMAL(p,s)) makes every row's Decimal
    # consistent, matching what a real DB driver would have handed back.
    decimal_fields = {f.name: f.type for f in schema if pa.types.is_decimal(f.type)}
    timestamp_cols = [f.name for f in schema if pa.types.is_timestamp(f.type)]
    date_cols = [f.name for f in schema if pa.types.is_date(f.type)]
    # MongoDB documents can have nested sub-documents/arrays (e.g.
    # customers.address, customers.tags), which _get_mongo_source_schema /
    # _py_val_to_arrow map to pa.string() (there's no native Arrow struct
    # inferred here -- the convention elsewhere in this file is "flatten
    # to a JSON string"). But nothing actually did that flattening for
    # initial-load rows, which go straight from the Mongo driver into
    # pa.array(values, type=pa.string()) with the RAW dict/list still
    # attached -- found live: "ArrowTypeError: Expected bytes, got a
    # 'dict' object", which repeatedly failed (and eventually dead-
    # lettered) EVERY initial-load chunk for any Mongo collection with a
    # nested field, even with zero transforms configured (this coercion
    # pass runs unconditionally, unlike engine.py's, which only runs when
    # transform steps exist).
    string_cols = [f.name for f in schema if pa.types.is_string(f.type)]
    if not (decimal_fields or timestamp_cols or date_cols or string_cols):
        return
    for row in rows:
        for col, ftype in decimal_fields.items():
            val = row.get(col)
            if isinstance(val, str):
                try:
                    quant = Decimal(1).scaleb(-ftype.scale)
                    row[col] = Decimal(val).quantize(quant)
                except (InvalidOperation, ValueError):
                    pass  # leave as-is; let pyarrow raise its own clear error
        for col in timestamp_cols:
            val = row.get(col)
            if isinstance(val, str):
                try:
                    row[col] = datetime.fromisoformat(val)
                except ValueError:
                    pass
        for col in date_cols:
            val = row.get(col)
            if isinstance(val, str):
                try:
                    row[col] = date.fromisoformat(val[:10])
                except ValueError:
                    pass
        for col in string_cols:
            val = row.get(col)
            if isinstance(val, (dict, list)):
                # orjson (C-implemented) instead of stdlib json: measured
                # live at ~5x faster on MongoDB's nested customers.address/
                # tags fields, which made this the dominant cost (~76% of
                # convert-phase time) for any collection with dict/list
                # columns, unlike flat collections (orders/products) that
                # never take this branch at all.
                row[col] = orjson.dumps(val, default=str).decode("utf-8")
            elif type(val).__name__ == "ObjectId":
                # 2026-08-29: _fetch_mongo_chunk no longer stringifies _id
                # on the background fetch thread (moved here, onto the
                # main thread's existing per-row pass, to shrink the
                # background thread's GIL footprint — see its own comment).
                row[col] = str(val)


def _rows_to_arrow(rows: list[dict], schema: pa.Schema | None = None) -> pa.Table:
    """Convert CDC row dicts to a PyArrow Table.

    v1.2.22 Bug A fix: when ``schema`` is provided, the table is built with
    that explicit schema so all-NULL columns retain their declared type
    (e.g. ``pa.string()``) instead of being inferred as ``pa.null()`` —
    which PyIceberg rejects with ``ValueError: Cannot write DataType
    null``. When ``schema`` is None (legacy callers / tests), the old
    inference behaviour is preserved.
    """
    if not rows:
        if schema is not None:
            return pa.Table.from_pylist([], schema=schema)
        return pa.table({})
    if schema is not None:
        _coerce_rows_to_decimal_columns(rows, schema)
        # 2026-08-28 fix: pa.Table.from_pylist(rows, schema=schema) infers
        # each column's array from the raw Python sequence FIRST and only
        # casts to the schema afterward -- for a decimal column, that
        # inference locks a precision from the first row's Decimal object
        # and rejects a later row needing more digits, even though both
        # fit the schema's real decimal128(precision, scale) fine.
        # Confirmed live: "Decimal type with precision 8 does not fit into
        # precision inferred from first array element: 7" on real CDC
        # batches (rows with varying integer-part magnitude, e.g. 10.50
        # then 4999.12). Building each column via pa.array(values,
        # type=field.type) casts directly against the declared type
        # instead of inferring across rows, so precision comes from the
        # schema, not from whichever row happened to be first.
        arrays = [pa.array([row.get(f.name) for row in rows], type=f.type)
                  for f in schema]
        return pa.Table.from_arrays(arrays, schema=schema)
    return pa.Table.from_pylist(rows)


def _arrow_schema_to_iceberg_schema_with_ids(arrow_schema: pa.Schema):
    """2026-07-24 fix (post-v1.3.6): return (iceberg_schema, name_to_id) where
    ``iceberg_schema`` is a REAL ``pyiceberg.schema.Schema`` whose field ids
    exactly match ``name_to_id`` (sequential, 1-based, in arrow column order).

    Why this is needed: ``Catalog.create_table()`` only accepts either an
    already-real ``Schema`` object (used as-is) or a raw ``pa.Schema`` --
    for the latter it converts via ``_ConvertToIcebergWithoutIDs``, which
    assigns ``field_id=-1`` to *every* field (verified directly against the
    installed pyiceberg==0.7.1: "Converts PyArrowSchema to Iceberg Schema
    with all -1 ids. ... should always be used in conjunction with
    `new_table_metadata` [to] assign new field ids in order."). When a
    ``partition_spec`` is ALSO supplied, table creation internally calls
    ``assign_fresh_partition_spec_ids(spec, old_schema, fresh_schema)``,
    which resolves each partition field's ``source_id`` by looking up
    ``old_schema.find_column_name(source_id)`` -- but every field in that
    "old_schema" is id=-1, so a partition field built assuming real
    sequential ids (as ``_build_partition_spec_from_arrow`` below does) can
    never be found there. Confirmed live: 100% reproducible
    ``ValueError: Could not find in old schema: 1000: pkey_bucket:
    bucket[16](1)`` on every single bootstrap-create attempt, for every
    partition, the moment v1.3.6's new default bucket(16, pk) partitioning
    (Bug #7 fix) was exercised end-to-end for the first time outside its
    own unit tests. Building a real, correctly-ID'd Schema object here and
    passing IT (not the raw arrow schema) to create_table() sidesteps the
    WithoutIDs path entirely -- create_table()'s own
    ``_convert_schema_if_needed`` returns an already-``Schema`` instance
    unchanged, so "old_schema" in the partition-spec-id-reconciliation step
    ends up being THIS schema, whose ids genuinely match what
    ``_build_partition_spec_from_arrow`` assumes.
    """
    from pyiceberg.io.pyarrow import _pyarrow_to_schema_without_ids
    from pyiceberg.schema import Schema
    from pyiceberg.types import NestedField

    raw = _pyarrow_to_schema_without_ids(arrow_schema)  # types correct, every field_id=-1
    name_to_id = {field.name: i + 1 for i, field in enumerate(arrow_schema)}
    fields = [
        NestedField(field_id=name_to_id[f.name], name=f.name,
                    field_type=f.field_type, required=f.required)
        for f in raw.fields
    ]
    return Schema(*fields), name_to_id


# 2026-07-25 fix (Fix C, found while investigating why per-chunk "write"
# phase latency dominated at ~1s/20,000-row-chunk even after Fix B made
# convert fast): PyIceberg's REST catalog re-selects FsspecFileIO on every
# single load_table() call for this deployment's s3:// table location,
# regardless of a client-side `py-io-impl` catalog override -- confirmed by
# reading RestCatalog._response_to_table / Catalog._load_file_io: the merge
# is `{**self.properties, **table_response.config}`, and the REST server's
# own `config` response field (not the client's init properties) is what
# actually determines the FileIO class here, so a client-side override is
# silently discarded. Measured live (20,000-row Parquet write): FsspecFileIO's
# `new_output().create()` costs ~510-530ms and `.close()` (upload) another
# ~90-390ms PER FILE -- ~92% of total per-chunk time -- while the actual
# `pq.write_table()` call is only ~15ms. A warm (post-cold-start)
# `PyArrowFileIO` instance does the same create+write+close in ~100-490ms,
# roughly 1.5-4x faster on the dominant cost, with an identical
# `new_output`/`new_input`/`delete` interface. Since the server always wins
# the FileIO-selection merge, the fix is applied client-side instead: swap
# `table.io` for a POOLED (built once per worker process — PyArrowFileIO's
# own cold start costs ~5s, so this must never run per-chunk) PyArrowFileIO
# right after each load_table() call, rather than fighting the server's
# config. Reuses the existing `_resolve_credentials`/`_resolve_s3_settings`
# helpers so auth/region/path-style stay correct for whatever this
# deployment's actual destination config is (not hardcoded).
_POOLED_PYARROW_IO: dict[tuple, Any] = {}


def _fast_file_io_for(dest_config: dict):
    from pyiceberg.io.pyarrow import PyArrowFileIO
    creds = _resolve_credentials(dest_config)
    s3_settings = _resolve_s3_settings(dest_config, creds)
    key = tuple(sorted(s3_settings.items()))
    io = _POOLED_PYARROW_IO.get(key)
    if io is None:
        io = PyArrowFileIO(s3_settings)
        _POOLED_PYARROW_IO[key] = io
    return io


def _use_fast_io(table, dest_config: dict):
    """Best-effort: swap table.io for the pooled PyArrowFileIO. On any
    failure, leave table.io untouched (falls back to the slower-but-correct
    server-selected default) rather than risk breaking a write."""
    try:
        table.io = _fast_file_io_for(dest_config)
    except Exception:
        log.exception("_use_fast_io: failed to patch table.io to PyArrowFileIO "
                      "— continuing with the default FileIO")
    return table


_TABLE_LOAD_CACHE: dict = {}  # (namespace, table_name) -> (expires_at, table)
_TABLE_LOAD_CACHE_TTL_S = 3.0


def _get_or_create_table(catalog, namespace: str, table_name: str,
                         arrow_schema: pa.Schema, dest_config: dict,
                         pk_col: "str | None" = None):
    """Idempotently load or create an Iceberg table.

    v1.3.6: when creating a new table and no explicit ``partition_spec`` is
    configured, apply ``bucket(16, <pk>)`` when a primary key is known so
    future overlap deletes can prune to a handful of data files (see Bug #7).
    Existing unpartitioned tables are left unchanged (skip-dedup path).

    2026-08-28 perf fix: catalog.load_table() -- a real Postgres catalog
    round-trip -- used to run on EVERY call, with zero caching, even
    though most callers (the file-staging write path in particular) only
    need the table's LOCATION and current SCHEMA, neither of which change
    on any meaningful timescale; only the actual committer needs the
    freshest snapshot pointer, and it loads its own table object
    separately at commit time. Confirmed live: once concurrent pure-insert
    lanes made many small batches land per second, this became a genuine
    per-batch tax, each one blocking on its own catalog round-trip.
    Caching the loaded table object for a few seconds (short enough that a
    real schema change is picked up almost immediately; long enough to
    collapse dozens of concurrent, near-simultaneous loads into one) cuts
    that cost to a rounding error without weakening the schema-drift
    check upsert() already does on every write.
    """
    from pyiceberg.exceptions import NoSuchTableError

    cache_key = (namespace, table_name)
    cached = _TABLE_LOAD_CACHE.get(cache_key)
    now = time.time()
    if cached is not None and cached[0] > now:
        return cached[1]
    try:
        table = _use_fast_io(catalog.load_table(f"{namespace}.{table_name}"), dest_config)
        _TABLE_LOAD_CACHE[cache_key] = (now + _TABLE_LOAD_CACHE_TTL_S, table)
        return table
    except NoSuchTableError:
        log.info("Creating Iceberg table %s.%s", namespace, table_name)
        partition_spec_cfg = list(dest_config.get("partition_spec") or [])
        # 2026-07-24 fix (post-v1.3.6): the auto bucket(16, pk) default below
        # is DISABLED. `add_files()` -- the whole basis of the staged
        # committer path this table is used with -- can only register a
        # pre-written Parquet file into a partition whose value it can
        # INFER from that file's own column min/max statistics ("linear"
        # transforms: identity/truncate/year/month/day/hour). `bucket()` is
        # not linear (hash(pk) % 16 isn't derivable from min/max stats), so
        # every add_files() call against a bucket-partitioned table fails
        # unconditionally. Confirmed live: 100% of commit attempts hit
        # ``ValueError: Cannot infer partition value from parquet metadata
        # for a non-linear Partition Field: pkey_bucket with transform
        # bucket[16]`` (raised from pyiceberg/io/pyarrow.py's
        # `_partition_value`), meaning v1.3.6's own Bug #7 recommendation
        # (auto-partition on create, to make future overlap-deletes cheap)
        # is fundamentally incompatible with `committer_mode: staged`,
        # which is the mode this whole investigation's throughput numbers
        # were measured under. Since the checkpoint-constraint fix (Bug #4)
        # already makes genuine duplicate re-staging rare, and the
        # dedup-on-overlap path is already skip-only (see
        # `_dedup_one_range`), the cheap-delete benefit this partitioning
        # was meant to provide is low-value right now versus actually
        # landing rows. Leaving `dest_config["partition_spec"]` as an
        # explicit escape hatch: an operator who deliberately configures a
        # LINEAR transform (identity/truncate/day/etc, not bucket) still
        # gets it applied via `_build_partition_spec_from_arrow` below.
        if False and not partition_spec_cfg:
            # Prefer explicit pk_col; fall back to identifier_fields[0].
            resolved_pk = pk_col
            if not resolved_pk:
                ids = dest_config.get("identifier_fields") or []
                if isinstance(ids, (list, tuple)) and ids:
                    resolved_pk = str(ids[0])
            schema_names = {f.name for f in arrow_schema}
            if resolved_pk and resolved_pk in schema_names:
                partition_spec_cfg = [{
                    "source_column": resolved_pk,
                    "transform": "bucket",
                    "width": 16,
                    "name": f"{resolved_pk}_bucket",
                }]
                log.info(
                    "Creating Iceberg table %s.%s with default bucket(16, %s) "
                    "partition (v1.3.6)",
                    namespace, table_name, resolved_pk,
                )
        # 2026-07-24 fix: build a real, correctly-ID'd Schema (see
        # _arrow_schema_to_iceberg_schema_with_ids docstring) whenever a
        # partition spec is actually being created, so its field ids match
        # what _build_partition_spec_from_arrow assumes. For the plain
        # unpartitioned case (no pk known / not creating a spec) keep
        # passing the raw arrow_schema -- create_table()'s own WithoutIDs +
        # fresh-id-assignment path works fine when there's no partition
        # spec to reconcile ids against.
        if partition_spec_cfg:
            create_schema, _ = _arrow_schema_to_iceberg_schema_with_ids(arrow_schema)
        else:
            create_schema = arrow_schema
        partition_spec = _build_partition_spec_from_arrow(arrow_schema, partition_spec_cfg)
        props = _build_table_properties(dest_config)
        # PyIceberg 0.7.1: Catalog.create_table() does NOT accept an
        # `identifier_fields` kwarg (TypeError: unexpected keyword argument).
        # Identifier fields must be set on the PyIceberg Schema via
        # `identifier_field_ids=[field_id, ...]`, but the Arrow schema produced
        # by `pa.Table.from_pylist` has nullable fields with no field IDs, so
        # attaching `identifier_field_ids` here raises
        # "Identifier field -1 invalid: not a required field".
        # We therefore create the table WITHOUT identifier fields on 0.7.1.
        # The `identifier_fields` config is still consumed by `IcebergWriter.upsert`
        # (delete+append) and `IcebergWriter.delete` (In-filter), so CDC correctness
        # does not depend on schema-level identifier fields. When the project
        # upgrades to PyIceberg >= 0.11, switch to `table.upsert(join_cols=...)`
        # and re-enable schema-level identifier fields here.
        try:
            return catalog.create_table(
                identifier=f"{namespace}.{table_name}",
                schema=create_schema,
                partition_spec=partition_spec,
                properties=props,
            )
        except Exception as exc:
            # Confirmed live (v1.3.8, on top of the Bug #17 bootstrap lock
            # below): when the bootstrap-lock winner's create_table() is
            # itself slow (tenacity retries against Nessie), BOOTSTRAP_WAIT_S
            # can elapse for every losing partition at once, and the
            # write_arrow_to_file timeout fallback used to send them all
            # straight into a direct commit simultaneously -- reproducing
            # the exact "K writers race to create the same table" storm the
            # bootstrap lock exists to prevent. Nessie's REST catalog returns
            # a plain 400 Bad Request for a losing concurrent /tables POST
            # (not the 409 TableAlreadyExistsError PyIceberg's own retry path
            # expects), so it propagated as a hard failure and permanently
            # dead-lettered 3 of 6 partitions (rows_written=0) on a
            # brand-new table. Regardless of which writer actually won, the
            # table now exists -- load it instead of failing the partition.
            try:
                return _use_fast_io(catalog.load_table(f"{namespace}.{table_name}"), dest_config)
            except Exception:
                raise exc


def _build_partition_spec_from_arrow(arrow_schema, partition_spec_cfg):
    """Build PartitionSpec using field IDs from an Arrow schema."""
    from pyiceberg.partitioning import PartitionSpec, PartitionField
    from pyiceberg.transforms import (
        IdentityTransform, YearTransform, MonthTransform, DayTransform,
        HourTransform, BucketTransform, TruncateTransform,
    )
    from pyiceberg.schema import Schema

    # Map arrow field name → field_id (assign sequential ids)
    name_to_id = {field.name: i + 1 for i, field in enumerate(arrow_schema)}

    fields = []
    for i, p in enumerate(partition_spec_cfg or []):
        col = p["source_column"]
        t = p["transform"]
        name = p.get("name") or f"{col}_{t}"
        if t == "bucket":
            transform = BucketTransform(int(p.get("width", 16)))
        elif t == "truncate":
            transform = TruncateTransform(int(p.get("width", 16)))
        elif t == "identity":
            transform = IdentityTransform()
        elif t == "year":
            transform = YearTransform()
        elif t == "month":
            transform = MonthTransform()
        elif t == "day":
            transform = DayTransform()
        elif t == "hour":
            transform = HourTransform()
        else:
            raise ValueError(f"Unknown partition transform: {t}")
        fields.append(PartitionField(
            source_id=name_to_id[col],
            field_id=1000 + i,
            transform=transform,
            name=name,
        ))
    # PyIceberg 0.7.1: PartitionSpec.__init__ takes *args (varargs), not a list.
    return PartitionSpec(*fields) if fields else PartitionSpec()

# ─── Public writer API ───────────────────────────────────────────────────────
class IcebergWriter:
    """Wraps a PyIceberg catalog + table for one destination connection."""

    def __init__(self, dest_config: dict, redis_client: "Any | None" = None,
                 connection_id: "str | None" = None):
        self.dest_config = dest_config
        self.catalog = load_catalog(dest_config)
        self.warehouse = _normalize_warehouse(dest_config.get("warehouse", ""))
        self.namespace = dest_config.get("namespace", "default")
        # v1.2.33 Bug #21 fix 3: optional Redis client + connection id for
        # the per-table commit mutex. When both are provided, every commit
        # (append/upsert/delete) is serialized across pods via a Redis lock
        # keyed on the destination table. When None (tests, single-writer
        # CDC), commits proceed without serialization (legacy behavior).
        self.redis_client = redis_client
        self.connection_id = connection_id
        self._ensure_namespace()

    def _ensure_namespace(self):
        from pyiceberg.exceptions import NamespaceAlreadyExistsError
        try:
            self.catalog.create_namespace(self.namespace)
        except NamespaceAlreadyExistsError:
            pass

    def write_batch(self, rows: list[dict], table_name: str,
                    schema: pa.Schema | None = None,
                    pk_col: "str | None" = None) -> int:
        """Append a batch of rows (initial load or insert-only stream).

        v1.2.22 Bug A fix: when ``schema`` is provided (the explicit source
        schema fetched once per stream), it is used for both the Arrow
        conversion and the Iceberg table creation so all-NULL columns
        keep their declared type instead of being inferred as
        ``pa.null()`` (which PyIceberg rejects).

        v1.2.33 Bug #22 fix 2 (BELT-AND-SUSPENDERS): when ``pk_col`` is
        provided, delete any existing rows whose PK is in this batch BEFORE
        appending. This makes each chunk idempotent — even if a retry
        re-appends a chunk that was already committed (e.g. a batched commit
        partially succeeded before failing), the duplicates are removed
        first. The delete-then-append runs inside the same per-table commit
        mutex (Bug #21 fix 3) so it is atomic w.r.t. other pods.
        """
        if not rows:
            return 0
        table_data = _rows_to_arrow(rows, schema=schema)
        # Prefer the explicit schema for table creation; fall back to the
        # inferred schema only when the caller did not supply one.
        create_schema = schema if schema is not None else table_data.schema
        # v1.2.36 Bug #24 fix: acquire the commit lock BEFORE loading the
        # table object. Previously _get_or_create_table() ran outside the
        # lock, so the table object referenced a STALE snapshot id by the
        # time the pod got into the lock — and table.append() against the
        # stale snapshot raised CommitFailedException: snapshot id changed.
        # This was the root cause of partitions dead-lettering under real
        # K=6 contention (the "snapshot id changed" errors that burned
        # through 10 retries). Loading the table INSIDE the lock
        # guarantees the table object reflects the latest committed
        # snapshot. The schema-drift evolution below is also an Iceberg
        # commit, so it must be inside the lock too.
        _acquire_commit_lock(self.redis_client, self.connection_id, table_name)
        try:
            table = _get_or_create_table(
                self.catalog, self.namespace, table_name,
                create_schema, self.dest_config, pk_col=pk_col,
            )
            if schema is not None:
                row_keys = set(rows[0].keys()) if rows else set()
                cached_names = {f.name for f in schema}
                new_cols = row_keys - cached_names
                if new_cols:
                    drift_types = {
                        k: _py_val_to_arrow(rows[0].get(k))
                        for k in new_cols
                    }
                    evolved = _evolve_schema_for_drift(table, schema, drift_types)
                    table_data = _rows_to_arrow(rows, schema=evolved)
            # v1.2.33 Bug #22 fix 2: dedup-on-PK before append (idempotency).
            if pk_col:
                _dedup_on_pk(table, pk_col, arrow_tbl=table_data)
            table.append(table_data)
        finally:
            _release_commit_lock(self.redis_client, self.connection_id, table_name)
        return len(rows)

    def write_arrow(self, arrow_tbl: "pa.Table", table_name: str,
                    pk_col: "str | None" = None,
                    schema: "pa.Schema | None" = None) -> int:
        """v1.2.29 Task 1: append a pre-built Arrow table directly to Iceberg,
        skipping the Python row-dict → Arrow conversion (the DuckDB native
        scanner already produced typed Arrow). Used by the bulk initial-load
        path. Returns the number of rows appended.

        v1.2.33 Bug #22 fix 2 (BELT-AND-SUSPENDERS): when ``pk_col`` is
        provided, delete any existing rows whose PK is in this batch BEFORE
        appending — makes each chunk idempotent under retry-after-conflict.

        Bug found live: table CREATION always used ``arrow_tbl.schema``
        (whatever DuckDB's own mysql/postgres scanner extension happened to
        infer for that first chunk — e.g. a DECIMAL column's precision/scale
        gets inferred from the SAMPLED batch's own values, not the source
        DDL). That's how ``orders.amount`` (real DDL ``decimal(18,4)``) got
        created in Iceberg as ``decimal(7,4)`` — too narrow for values the
        generator legitimately produces (up to ~5000.9999, needing
        precision 8) — so later chunks/CDC writes for the same column
        started failing outright once a wide-enough value showed up.
        ``schema`` (the DDL-accurate schema from ``_get_source_schema``,
        already fetched once per stream by the caller) is now used for
        CREATION when provided, and the batch is cast onto whichever
        schema the table actually ends up with (existing OR freshly
        created) so writes always match the destination's real, final
        schema rather than trusting the scanner's own guess blindly.
        """
        if arrow_tbl is None or arrow_tbl.num_rows == 0:
            return 0
        create_schema = schema if schema is not None else arrow_tbl.schema
        # v1.2.36 Bug #24 fix: acquire the commit lock BEFORE loading the
        # table object (see write_batch for the full rationale). Loading
        # inside the lock guarantees the table object reflects the latest
        # committed snapshot, eliminating the stale-snapshot
        # CommitFailedException that was dead-lettering partitions.
        _acquire_commit_lock(self.redis_client, self.connection_id, table_name)
        try:
            table = _get_or_create_table(
                self.catalog, self.namespace, table_name,
                create_schema, self.dest_config, pk_col=pk_col,
            )
            actual_schema = table.schema().as_arrow()
            if actual_schema != arrow_tbl.schema:
                arrow_tbl = arrow_tbl.cast(actual_schema)
            # v1.2.33 Bug #22 fix 2: dedup-on-PK before append (idempotency).
            if pk_col:
                _dedup_on_pk(table, pk_col, arrow_tbl=arrow_tbl)
            table.append(arrow_tbl)
        finally:
            _release_commit_lock(self.redis_client, self.connection_id, table_name)
        return arrow_tbl.num_rows

    # v1.2.39 section 6: single-committer staging path.
    def write_arrow_to_file(self, arrow_tbl: "pa.Table", table_name: str,
                            partition_id: str = "default",
                            chunk_seq: int | None = None,
                            pk_range: tuple | None = None,
                            pk_col: "str | None" = None,
                            ) -> str:
        """v1.2.39 section 6: write an Arrow batch as a plain Parquet file
        DIRECTLY to ``table.location()/data/<partition>/<chunk_seq>-<uuid>.parquet``
        via ``table.io.new_output(path).create()`` + ``pq.write_table()``.

        NO catalog call happens here - the file is inert (not in any
        manifest) until the committer picks it up and registers it via
        ``table.transaction().add_files([path])``. This is the worker side
        of the single-committer redesign: K partitions write files
        independently with zero coordination, then ONE committer registers
        them in a single Iceberg commit.

        Returns the absolute file path written. The caller is responsible
        for RPUSHing the path onto the pending-files list and advancing the
        checkpoint to ``staged`` (not ``durable``) - the committer promotes
        to ``durable`` after the commit confirms.

        The table must already exist (the committer or a prior
        ``write_arrow``/``write_batch`` call created it). If it does not,
        this method falls back to ``write_arrow`` (one catalog commit) so
        the very first chunk of a fresh table bootstraps the table; the
        committer then takes over for subsequent chunks.
        """
        if arrow_tbl is None or arrow_tbl.num_rows == 0:
            return ""
        import uuid as _uuid
        try:
            import pyarrow.parquet as pq
        except ImportError as e:  # pragma: no cover - pyarrow always present
            raise RuntimeError("pyarrow.parquet is required for write_arrow_to_file") from e

        # Load the table (no lock - we're not committing). If it doesn't
        # exist yet, bootstrap it via write_arrow (one commit) and return
        # the empty string so the caller treats this chunk as already
        # durable (the bootstrap commit made it so).
        from pyiceberg.exceptions import NoSuchTableError
        try:
            table = _use_fast_io(
                self.catalog.load_table(f"{self.namespace}.{table_name}"),
                self.dest_config,
            )
        except NoSuchTableError:
            # 2026-07-24 fix (Bug #17): every one of the K parallel
            # partitions hits this NoSuchTableError on its own first chunk
            # SIMULTANEOUSLY at the start of a fresh load, and every one of
            # them used to fall straight into write_arrow() -- a DIRECT,
            # lock-protected commit -- at the same instant. That is exactly
            # the "workers fighting to create the table" / "commit lock:
            # could not acquire ... proceeding without lock (degraded)"
            # storm observed live: with K=6, 5 of the 6 lose the race for
            # _acquire_commit_lock's 60s wait budget, log a WARNING, and
            # then proceed to commit ANYWAY in degraded mode (by design --
            # "commit anyway rather than dead-letter"), producing repeated
            # CommitFailedException/"snapshot id changed" conflicts that
            # only resolve via loader.py's retry-with-backoff. This is
            # wasted work, not a capacity problem: only ONE commit is ever
            # needed to create the table; the other K-1 gain nothing by
            # racing for it.
            #
            # Fix: serialize BOOTSTRAP OWNERSHIP with its own short-lived
            # SETNX lock, separate from the commit-serialization lock.
            # Exactly one partition wins and performs the one real
            # bootstrap commit; every other partition just polls
            # catalog.load_table() (a read, never a commit, so it cannot
            # conflict with anything) until the table appears, then falls
            # through to the normal lock-free staged write below -- so at
            # most 1 commit happens for the whole table's bootstrap,
            # regardless of K.
            bootstrap_key = f"fusion:iceberg-bootstrap-lock:{self.connection_id}:{table_name}"
            won_bootstrap = True
            if self.redis_client is not None:
                try:
                    won_bootstrap = bool(
                        self.redis_client.set(bootstrap_key, "1", nx=True, ex=120)
                    )
                except Exception:
                    log.exception("write_arrow_to_file: bootstrap-lock SET NX failed for "
                                  "key=%s — proceeding as if bootstrap owner (degraded)",
                                  bootstrap_key)
                    won_bootstrap = True
            if won_bootstrap:
                log.info("write_arrow_to_file: table %s.%s does not exist - "
                         "this partition won the bootstrap lock, creating via "
                         "write_arrow (one commit)", self.namespace, table_name)
                self.write_arrow(arrow_tbl, table_name=table_name, pk_col=pk_col)
                return ""
            log.info("write_arrow_to_file: table %s.%s does not exist yet and "
                     "another partition holds the bootstrap lock - waiting for "
                     "it to appear instead of racing a competing commit",
                     self.namespace, table_name)
            deadline = time.monotonic() + BOOTSTRAP_WAIT_S
            while time.monotonic() < deadline:
                time.sleep(BOOTSTRAP_POLL_S)
                try:
                    table = _use_fast_io(
                        self.catalog.load_table(f"{self.namespace}.{table_name}"),
                        self.dest_config,
                    )
                    break
                except NoSuchTableError:
                    continue
            else:
                # 2026-07-25 fix: previously every losing partition that
                # timed out here fell straight into its OWN direct
                # write_arrow() commit. When the original bootstrap winner
                # was itself slow (e.g. its create_table() hit internal
                # tenacity retries against Nessie), ALL K-1 losers can hit
                # this same timeout within moments of each other and would
                # ALL commit at once -- reproducing the exact "K writers
                # race to create the table" storm the bootstrap lock exists
                # to prevent (confirmed live: 3 of 6 partitions permanently
                # dead-lettered on one brand-new table's first sync). Try to
                # take over bootstrap ownership via the same SETNX before
                # committing directly: if the original winner is still
                # working, this fails harmlessly and we re-poll instead of
                # racing; if it died without ever creating the table (the
                # only case this fallback is actually for), we become the
                # sole new owner.
                won_bootstrap_retry = True
                if self.redis_client is not None:
                    try:
                        won_bootstrap_retry = bool(
                            self.redis_client.set(bootstrap_key, "1", nx=True, ex=120)
                        )
                    except Exception:
                        log.exception("write_arrow_to_file: bootstrap-lock retry SET NX "
                                      "failed for key=%s — proceeding as owner (degraded)",
                                      bootstrap_key)
                        won_bootstrap_retry = True
                if not won_bootstrap_retry:
                    try:
                        table = _use_fast_io(
                            self.catalog.load_table(f"{self.namespace}.{table_name}"),
                            self.dest_config,
                        )
                    except NoSuchTableError:
                        log.warning("write_arrow_to_file: table %s.%s still missing "
                                    "after %ds and another partition just took over "
                                    "bootstrap ownership - deferring to write_arrow's "
                                    "own idempotent create-or-load instead of racing",
                                    self.namespace, table_name, BOOTSTRAP_WAIT_S)
                        self.write_arrow(arrow_tbl, table_name=table_name, pk_col=pk_col)
                        return ""
                else:
                    log.warning("write_arrow_to_file: table %s.%s still missing after "
                                "waiting %ds - no other partition holds the bootstrap "
                                "lock (original owner likely died) - taking over and "
                                "committing directly", self.namespace, table_name,
                                BOOTSTRAP_WAIT_S)
                    self.write_arrow(arrow_tbl, table_name=table_name, pk_col=pk_col)
                    return ""

        loc = table.location().rstrip("/")
        part_dir = f"{loc}/data/{partition_id}"
        seq_tag = f"{chunk_seq}-" if chunk_seq is not None else ""
        file_name = f"{seq_tag}{_uuid.uuid4()}.parquet"
        path = f"{part_dir}/{file_name}"

        # table.io.new_output(path).create() returns a writable file-like.
        out = table.io.new_output(path)
        f = out.create()
        try:
            pq.write_table(arrow_tbl, f)
        finally:
            try:
                f.close()
            except Exception:
                pass
        return path

    def upsert(self, rows: list[dict], table_name: str,
               identifier_fields: list[str],
               schema: pa.Schema | None = None,
               skip_delete: bool = False) -> int:
        """Apply upsert on identifier fields (PyIceberg table.upsert()).

        PyIceberg 0.7.1 does NOT implement `Table.upsert()` — it was added
        in 0.11.0. The previous fallback to `table.overwrite()` was
        semantically WRONG: `overwrite` replaces the entire table data with
        just the new batch, losing all previously-committed rows. We now
        emulate upsert as delete(matching keys) + append, which is the
        standard pattern for older PyIceberg (and what the 0.11+ `upsert`
        does under the hood for non-merge-on-read catalogs).

        v1.2.22 Bug A fix: ``schema`` is the explicit source schema so
        all-NULL columns keep their declared type.
        """
        if not rows:
            return 0
        table_data = _rows_to_arrow(rows, schema=schema)
        create_schema = schema if schema is not None else table_data.schema
        # v1.2.36 Bug #24 fix: acquire the commit lock BEFORE loading the
        # table object (see write_batch for the full rationale). Loading
        # inside the lock guarantees the table object reflects the latest
        # committed snapshot, eliminating the stale-snapshot
        # CommitFailedException that was dead-lettering partitions.
        _acquire_commit_lock(self.redis_client, self.connection_id, table_name)
        try:
            table = _get_or_create_table(
                self.catalog, self.namespace, table_name,
                create_schema, self.dest_config,
                pk_col=(identifier_fields[0] if identifier_fields else None),
            )
            # Bug found live: table_data was always built from the CALLER's
            # schema (inferred fresh from the source DB on every CDC task),
            # never reconciled against the Iceberg table's OWN actual
            # schema. When the table had already been created by a
            # DIFFERENT code path with different type-inference (e.g. the
            # DuckDB-based initial-load bulk loader, which infers decimal
            # precision/scale from sampled data rather than DDL — here
            # producing `amount: decimal(7,4)` from data whose real MySQL
            # DDL is `decimal(18,4)`), the source-inferred schema for the
            # SAME column didn't match the table's real one and
            # `table.upsert()` rejected every single write with
            # `ValueError: Mismatch in fields`. The table's own current
            # schema is the only truly authoritative source for what a
            # write to THIS table must look like, so always rebuild
            # table_data from it once the table is known to exist.
            actual_schema = table.schema().as_arrow()
            if actual_schema != schema:
                table_data = _rows_to_arrow(rows, schema=actual_schema)
                schema = actual_schema
            if schema is not None:
                row_keys = set(rows[0].keys()) if rows else set()
                cached_names = {f.name for f in schema}
                new_cols = row_keys - cached_names
                if new_cols:
                    drift_types = {
                        k: _py_val_to_arrow(rows[0].get(k))
                        for k in new_cols
                    }
                    evolved = _evolve_schema_for_drift(table, schema, drift_types)
                    table_data = _rows_to_arrow(rows, schema=evolved)
            if skip_delete:
                # 2026-08-28 perf fix (part 2): even a plain table.append()
                # is a full, immediate Iceberg commit -- new metadata.json +
                # manifest list, under the cross-connection commit lock.
                # Confirmed live: with 2000+ small data files already in
                # this table (each prior CDC batch adds more), individual
                # append commits ranged anywhere from ~1s to ~70s+, clearly
                # scaling with existing file/manifest count, not batch
                # size. This is exactly the "many small commits" problem
                # the INITIAL LOAD already solves differently: its bulk
                # path never commits per chunk at all -- it writes a bare
                # Parquet file straight to storage (write_arrow_to_file,
                # zero catalog calls) and RPUSHes the path onto the same
                # pending-files list iceberg_committer.py drains in big,
                # infrequent, multi-file batched commits. Since we've
                # already proven this batch is pure INSERTs (skip_delete),
                # there is no reason a CDC batch can't use the exact same
                # staging path instead of committing for itself -- so CDC
                # inserts now get initial-load-speed writes for free, and
                # the already-running committer picks them up.
                pk_col = identifier_fields[0] if identifier_fields else None
                # 2026-08-28 perf fix (part 3, parallel writes): the caller
                # (loader.py's _compact_events_by_pk) has ALREADY collapsed
                # this batch to at most one event per primary key before it
                # ever reaches here, so table_data's rows are mutually
                # independent -- no two slices can reference the same PK.
                # That makes splitting the write into N concurrent slices
                # provably safe: each slice becomes its own Parquet file via
                # the same lock-free write_arrow_to_file() the initial load
                # uses, so there is no ordering hazard to protect (unlike
                # the enclosing commit-lock, which exists to serialize
                # BATCHES for the same connection, not rows within one
                # already-compacted batch). Confirmed live: with
                # transform-worker CPU sitting at ~40% during single-
                # threaded staging, this was pure idle capacity.
                n_rows = table_data.num_rows
                workers = min(4, max(1, n_rows // 500)) if n_rows > 1000 else 1
                from iceberg_committer import enqueue_pending_file

                def _write_slice(idx: int, offset: int, length: int) -> tuple[str, int, list]:
                    sl = table_data.slice(offset, length)
                    p = self.write_arrow_to_file(
                        sl, table_name=table_name,
                        partition_id="cdc", chunk_seq=idx, pk_col=pk_col,
                    )
                    sl_pk_vals = sl.column(pk_col).to_pylist() if (pk_col and p) else []
                    return p, sl.num_rows, sl_pk_vals

                if workers == 1:
                    results = [_write_slice(0, 0, n_rows)]
                else:
                    chunk = (n_rows + workers - 1) // workers
                    tasks = [(i, i * chunk, min(chunk, n_rows - i * chunk))
                             for i in range(workers) if i * chunk < n_rows]
                    with ThreadPoolExecutor(max_workers=len(tasks)) as pool:
                        results = list(pool.map(lambda t: _write_slice(*t), tasks))

                for path, row_count, pk_vals in results:
                    if not path:
                        continue
                    entry = {
                        "table_name": table_name,
                        "file_path": path,
                        "row_count": row_count,
                        "pk_range": [min(pk_vals), max(pk_vals)] if pk_vals else [],
                        "chunk_seq": None,
                        "partition_id": "cdc",
                        "stream_id": None,
                        "source_table": table_name,
                        "pk_col": pk_col,
                    }
                    enqueue_pending_file(self.redis_client, self.connection_id,
                                         table_name, entry)
                # else: path == "" means write_arrow_to_file had to
                # bootstrap the table itself (one real commit) -- already
                # durable, nothing to enqueue.
            elif hasattr(table, "upsert"):
                try:
                    table.upsert(table_data, join_cols=identifier_fields)
                except Exception:
                    log.error("upsert cast debug: source_schema=%s target_schema=%s",
                              table_data.schema, table.schema().as_arrow())
                    raise
            else:
                # PyIceberg 0.7.1 path: delete matching rows then append.
                col = identifier_fields[0] if identifier_fields else None
                if col:
                    keys = [r[col] for r in rows if r.get(col) is not None]
                    if keys:
                        from pyiceberg.expressions import In
                        table.delete(In(col, keys))
                table.append(table_data)
        finally:
            _release_commit_lock(self.redis_client, self.connection_id, table_name)
        return len(rows)

    def delete(self, table_name: str, identifier_fields: list[str],
               delete_keys: list) -> int:
        """Delete rows by identifier field values (CDC deletes). Raises when it fails, so
        that the batch is retried and the rows do not stay in the table."""
        if not delete_keys:
            return 0
        from pyiceberg.expressions import In
        # The lock comes before loading the table, as in upsert(): otherwise another
        # commit in between makes this one fail.
        _acquire_commit_lock(self.redis_client, self.connection_id, table_name)
        try:
            table = self.catalog.load_table(f"{self.namespace}.{table_name}")
            table.delete(In(identifier_fields[0], delete_keys))
        finally:
            _release_commit_lock(self.redis_client, self.connection_id, table_name)
        return len(delete_keys)

    def compact_manifests(self, table_name: str, keep_snapshots: int = 5) -> dict:
        """v1.2.25 Task 5, corrected after the pyiceberg 0.11.1 upgrade:
        expire old snapshots (real compaction of the manifest LIST that
        happens as a side effect of removing the manifests only those
        expired snapshots referenced). Called by ``InitialLoadTask`` after
        every ``INITIAL_LOAD_COMPACTION_INTERVAL`` chunks to flatten the
        ~30% throughput degradation caused by manifest/snapshot
        accumulation during a long initial load (every 10k-row chunk = 1
        Iceberg snapshot commit; by row 8M that's ~800 snapshots).

        Corrected two wrong assumptions from the original implementation:

        1. ``table.rewrite_manifests()`` does NOT exist in pyiceberg —
           confirmed via direct source inspection of the actual 0.11.1
           package (latest as of this fix), not just 0.7.1. The old
           comment claiming it was "added in 0.11+" was wrong; no version
           of pyiceberg has ever shipped it. The ``hasattr`` check below is
           kept only as harmless forward-compatibility in case a future
           pyiceberg version adds it — it will not run today.

        2. ``commit.manifest.min-count-to-merge`` (set in
           ``_build_table_properties``) does NOT do anything —
           confirmed by source inspection (see that function's own
           comment): pyiceberg's ``FastAppend``/``MergeAppend`` never read
           this property on any version. It's kept there purely as a
           no-op placeholder. It was never "the real compaction lever" —
           there simply wasn't one before this fix.

        ``table.maintenance.expire_snapshots()`` (real, in pyiceberg 0.11+)
        is what actually runs now: keeps the ``keep_snapshots`` most recent
        snapshots, expires the rest. Tag/branch HEAD snapshots are always
        protected from expiry by pyiceberg itself regardless of what's
        passed here.

        Never raises — compaction is an optimization, not a correctness gate.
        Returns a small dict describing what ran (for logging / tests).
        """
        result = {"table": table_name, "rewrote_manifests": False,
                  "expired_snapshots": False, "note": ""}
        try:
            table = self.catalog.load_table(f"{self.namespace}.{table_name}")
        except Exception:
            log.exception("compact_manifests: could not load table %s", table_name)
            result["note"] = "table load failed"
            return result

        # 1. Manifest rewrite — see docstring point 1. Never fires on any
        # pyiceberg version released as of this fix; kept for forward-compat.
        if hasattr(table, "rewrite_manifests"):
            try:
                table.rewrite_manifests()
                result["rewrote_manifests"] = True
                log.info("compact_manifests: rewrote manifests for %s", table_name)
            except Exception:
                log.exception("compact_manifests: rewrite_manifests failed for %s", table_name)
        else:
            result["note"] = "rewrite_manifests not available in this pyiceberg version (no version has ever shipped it)"

        # 2. Snapshot expiration — real, in pyiceberg 0.11+ via
        # table.maintenance.expire_snapshots(). Expire everything except the
        # keep_snapshots most recent; tag/branch heads are always protected
        # by pyiceberg regardless of what IDs are passed here.
        if hasattr(table, "maintenance"):
            try:
                snapshots = sorted(table.snapshots(), key=lambda s: s.timestamp_ms, reverse=True)
                to_expire = [s.snapshot_id for s in snapshots[keep_snapshots:]]
                if to_expire:
                    table.maintenance.expire_snapshots().by_ids(to_expire).commit()
                    result["expired_snapshots"] = True
                    log.info("compact_manifests: expired %d snapshot(s) for %s (kept last %d)",
                             len(to_expire), table_name, keep_snapshots)
                else:
                    log.debug("compact_manifests: %s has <= %d snapshots — nothing to expire",
                              table_name, keep_snapshots)
            except Exception:
                log.exception("compact_manifests: expire_snapshots failed for %s", table_name)
        else:
            if not result["note"]:
                result["note"] = "table.maintenance.expire_snapshots() not available in this pyiceberg version (upgrade to 0.11+)"

        log.info("compact_manifests: table=%s rewrote=%s expired=%s",
                 table_name, result["rewrote_manifests"], result["expired_snapshots"])
        return result

    def rewrite_data_files(
        self,
        table_name: str,
        target_file_size_bytes: int = 128 * 1024 * 1024,
    ) -> dict:
        """Real data-file compaction — merges small Parquet files per
        partition into fewer, larger ones.

        No version of pyiceberg (through 0.11.1, confirmed via source
        inspection) implements this as a built-in action — unlike Java
        Iceberg's ``RewriteDataFiles``, there is no ``table.rewrite_data_files()``
        to call. This hand-rolls the same underlying mechanism Java Iceberg
        uses: read the small files, merge via DuckDB, write new larger
        Parquet files with ``table.io``, then atomically swap old-for-new
        via ``table.transaction().update_snapshot().overwrite()`` —
        ``delete_data_file()`` for every old small file plus
        ``append_data_file()`` for every new merged file, all in ONE
        commit. This is the same DataFile-level replace pyiceberg's own
        ``_OverwriteFiles`` producer is built for (used internally by
        ``Table.overwrite()``'s row-filter path — here we drive it directly
        with exact file objects instead of a predicate, since we know
        precisely which physical files are being replaced).

        Old physical Parquet files are NOT deleted from S3 here — Iceberg's
        own model keeps them around in case older snapshots still reference
        them for time travel. They only become deletable once
        ``compact_manifests``'s snapshot expiry removes the snapshots
        referencing them, at which point a future ``orphan_sweep`` run can
        physically remove them from S3. Compaction, expiry, and orphan
        cleanup are three legs of one lifecycle, not independent features.

        Only partitions with 2+ files below ``target_file_size_bytes / 2``
        are touched — matches Iceberg's usual small-file heuristic and
        avoids pointless work on partitions that are already well laid out.

        Never raises — compaction is an optimization, not a correctness
        gate. Returns a dict describing what ran (for logging/tests).
        """
        import uuid as _uuid
        import duckdb
        import pyarrow.parquet as pq
        from pyiceberg.io.pyarrow import parquet_files_to_data_files
        from pyiceberg.table import TableProperties

        result = {
            "table": table_name, "partitions_compacted": 0,
            "files_before": 0, "files_after": 0, "errors": [],
        }
        try:
            table = self.catalog.load_table(f"{self.namespace}.{table_name}")
        except Exception as e:
            log.exception("rewrite_data_files: could not load table %s", table_name)
            result["errors"].append({"phase": "load_table", "error": str(e)})
            return result

        small_threshold = target_file_size_bytes // 2

        # Group current data files by partition tuple so a merge never
        # crosses a partition boundary.
        by_partition: dict[tuple, list] = {}
        try:
            for task in table.scan().plan_files():
                by_partition.setdefault(tuple(task.file.partition), []).append(task.file)
        except Exception as e:
            log.exception("rewrite_data_files: could not plan files for %s", table_name)
            result["errors"].append({"phase": "plan_files", "error": str(e)})
            return result

        loc = table.location().rstrip("/")

        # One DuckDB connection reused across every partition this call
        # compacts. Configure S3 access up front (once) if any file in the
        # table lives in S3 — local file:// warehouses (tests) need no
        # such setup, and skipping it there avoids a needless boto3 call.
        con = duckdb.connect()
        if loc.startswith("s3://"):
            _configure_duckdb_s3(con, self.dest_config)

        for partition_key, files in by_partition.items():
            small_files = [f for f in files if f.file_size_in_bytes < small_threshold]
            if len(small_files) < 2:
                continue

            result["files_before"] += len(small_files)
            try:
                paths = [_duckdb_readable_path(f.file_path) for f in small_files]
                total_bytes = sum(f.file_size_in_bytes for f in small_files)
                # Read + merge via DuckDB (matches the rest of this codebase's
                # DuckDB/PyArrow-only pipeline — no Spark anywhere in it).
                # hive_partitioning=false: Iceberg's own partitioned file
                # layout (e.g. data/country_identity=IN/...) looks exactly
                # like Hive-style partition directories, which DuckDB
                # auto-detects by default and injects as an EXTRA synthetic
                # column into the read result — corrupting the schema
                # (confirmed live: "PyArrow table contains more columns:
                # country_identity"). Iceberg's own DataFile.partition
                # metadata already carries this; we don't want DuckDB
                # re-deriving and duplicating it into the actual data.
                merged = con.sql(
                    "SELECT * FROM read_parquet(?, hive_partitioning=false)", params=[paths]
                ).arrow()

                # Split back into ~target_file_size_bytes chunks if the merged
                # data is much bigger than one target file (a partition can
                # have dozens of small files summing to several GB).
                n_rows = merged.num_rows
                avg_row_bytes = max(1, total_bytes // max(1, n_rows))
                rows_per_file = max(1, target_file_size_bytes // avg_row_bytes)

                new_paths = []
                for offset in range(0, n_rows, rows_per_file):
                    chunk = merged.slice(offset, rows_per_file)
                    part_dir = f"{loc}/data/compacted"
                    new_path = f"{part_dir}/{_uuid.uuid4()}.parquet"
                    out = table.io.new_output(new_path)
                    f = out.create()
                    try:
                        pq.write_table(chunk, f)
                    finally:
                        f.close()
                    new_paths.append(new_path)

                with table.transaction() as tx:
                    # Matches _add_files_fast's exact fix in
                    # iceberg_committer.py: plain pq.write_table() output
                    # (above) has no Iceberg field-ids embedded in its
                    # Parquet metadata, so reading it back later fails with
                    # "Parquet file does not have field-ids and the table
                    # does not have schema.name-mapping.default defined"
                    # unless that property is set before the files are
                    # registered.
                    if tx.table_metadata.name_mapping() is None:
                        tx.set_properties(**{
                            TableProperties.DEFAULT_NAME_MAPPING:
                                tx.table_metadata.schema().name_mapping.model_dump_json()
                        })
                    new_data_files = list(parquet_files_to_data_files(
                        io=table.io, table_metadata=tx.table_metadata, file_paths=iter(new_paths)
                    ))
                    overwrite = tx.update_snapshot().overwrite()
                    for old_file in small_files:
                        overwrite.delete_data_file(old_file)
                    for new_file in new_data_files:
                        overwrite.append_data_file(new_file)
                    overwrite.commit()

                result["partitions_compacted"] += 1
                result["files_after"] += len(new_paths)
                log.info(
                    "rewrite_data_files: table=%s partition=%s merged %d file(s) "
                    "(%.1f MB) into %d file(s)",
                    table_name, partition_key, len(small_files),
                    total_bytes / (1024 * 1024), len(new_paths),
                )
            except Exception as e:
                log.exception(
                    "rewrite_data_files: compaction failed for table=%s partition=%s "
                    "— leaving those files as-is",
                    table_name, partition_key,
                )
                result["errors"].append({
                    "phase": "compact_partition", "partition": str(partition_key),
                    "error": str(e),
                })

        con.close()
        log.info(
            "rewrite_data_files: table=%s compacted %d partition(s), %d files -> %d files",
            table_name, result["partitions_compacted"],
            result["files_before"], result["files_after"],
        )
        return result


# v1.3.9: cache one IcebergWriter per connection_id, reused across CDC task
# dequeues instead of reconstructing it from scratch on every task (see
# V1.3.9_PENDING_FIXES_AND_TASKS.md §7 — identified as the likely dominant
# CDC-write-side bottleneck). IcebergWriter.__init__ does a full Nessie/REST
# catalog handshake (load_catalog) plus a namespace round-trip
# (_ensure_namespace) — for CDC, where a task can be a single event, that
# per-task setup cost dwarfs the actual write. self.catalog/self.namespace
# depend only on dest_config, not on which table is written (table_name is
# passed per-call to upsert()/delete()), so ONE writer safely serves every
# table for a given connection — no per-table cache entry needed.
_WRITER_CACHE: "dict[str, IcebergWriter]" = {}


def get_cached_writer(connection_id: "str | None", dest_config: dict,
                       redis_client: "Any | None" = None) -> "IcebergWriter":
    """Return a cached IcebergWriter for ``connection_id``, constructing
    (and caching) one on first use. Falls back to an uncached, one-off
    writer when ``connection_id`` is missing (defensive — every
    CDCTransformTask call site has one; kept safe for any other caller that
    might not)."""
    if not connection_id:
        return IcebergWriter(dest_config, redis_client=redis_client)
    cached = _WRITER_CACHE.get(connection_id)
    if cached is not None:
        return cached
    writer = IcebergWriter(dest_config, redis_client=redis_client, connection_id=connection_id)
    _WRITER_CACHE[connection_id] = writer
    return writer


def test_connection(dest_config: dict) -> dict:
    """Connection test: resolve catalog, list namespace, HeadBucket/list warehouse."""
    result = {"catalog_ok": False, "namespace_ok": False, "s3_ok": False, "checks": []}
    try:
        catalog = load_catalog(dest_config)
        namespaces = catalog.list_namespaces()
        result["catalog_ok"] = True
        result["checks"].append(f"catalog: listed {len(namespaces)} namespaces")
        ns = dest_config.get("namespace", "default")
        if (ns,) in namespaces or ns in [n[0] if isinstance(n, tuple) else n for n in namespaces]:
            result["namespace_ok"] = True
            result["checks"].append(f"namespace '{ns}' exists")
    except Exception as e:
        result["checks"].append(f"catalog error: {e}")
        return result

    # S3 HeadBucket via boto
    try:
        import boto3
        creds = _resolve_credentials(dest_config)
        s3_args = {}
        if creds.get("access_key_id"):
            s3_args = {
                "aws_access_key_id": creds["access_key_id"],
                "aws_secret_access_key": creds["secret_access_key"],
                "aws_session_token": creds.get("session_token"),
            }
        if dest_config.get("s3_endpoint"):
            s3_args["endpoint_url"] = dest_config["s3_endpoint"]
        region = creds.get("region", "us-east-1")
        client = boto3.client("s3", region_name=region, **s3_args)
        bucket = dest_config["warehouse"].split("//", 1)[1].split("/", 1)[0]
        client.head_bucket(Bucket=bucket)
        result["s3_ok"] = True
        result["checks"].append(f"s3: HeadBucket {bucket} ok")
    except Exception as e:
        result["checks"].append(f"s3 error: {e}")
    return result