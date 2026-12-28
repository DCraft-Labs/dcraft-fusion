"""Settings kept as JSON on sources and destinations: what of them is a secret.

A value is shown and stored in clear only under a name of ``HARMLESS``. Everything else, a field
that nobody here has heard of included, is stored encrypted (``SealedJSON``) and comes back from the
API as stars. A new setting that is no secret must be added to the list, or its value shows as stars.
"""
from __future__ import annotations

import json
import logging
import re
from typing import Any, Callable, Dict, Optional

from cryptography.fernet import InvalidToken
from fastapi import HTTPException, status
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.types import TypeDecorator

from app.utils.crypto import decrypt_secret, encrypt_secret

log = logging.getLogger(__name__)

HIDDEN = "********"
PREFIX = "secret:"
# Encrypted by their own code already. Answers handle them apart.
OWN_CARE = ("connect", "password_encrypted")

HARMLESS = frozenset("""
host hosts port database database_name dbname schema schema_name default_schema username user user_name role account region location project
name description type kind enabled status method scope url uri endpoint path bucket bucket_name path_prefix format compression
output_format write_mode batch_size table tables columns timezone charset engine snapshot_mode initial_load_destination
ssl_enabled ssl_mode ssl_ca ssl_cert ca_cert client_cert
tunnel_enabled tunnel_host tunnel_port tunnel_username tunnel_auth_method tunnel_host_key
cdc replication_config replication_method publication publication_name replication_slot slot_name server_id plugin_name plugin
binlog_format binlog_position gtid_mode start_position start_lsn
auth_source replica_set read_preference extra_hosts sample_size discovery_timeout_ms change_model poll_seconds cursor_column assigned_worker_id
catalog_type catalog_name catalog_uri catalog_oauth_uri catalog_scope hive_uri dynamodb_region namespace warehouse storage storage_access
nessie_uri nessie_ref nessie_warehouse rest_sigv4 rest_signing_name glue_region glue_endpoint glue_account_id glue_skip_archive
gcp_project_id s3_endpoint s3_region s3_path_style s3_force_virtual_addressing s3_compat_mode s3_anonymous s3_proxy_uri s3_connect_timeout
s3_request_timeout s3_access_key_id aws_access_key_id aws_region auth_mode target_role_arn service_account_role_arn external_id
role_session_name same_creds_for_catalog_and_s3 sse_type sse_kms_key_id
format_version max_format_version readers parquet_compression object_storage_enabled partitioned_paths write_metadata_delete_after_commit
partition_spec partition_by identifier_fields sort_order target_file_size_mb commit_interval_seconds
warehouse_id text_columns moved_at old_streams write_permissions_validated rights_table rights_column principals_table access_table
""".split())
# Maps from names to names, whatever these are.
_OPEN = ("schema_mapping", "routing_tables")
_PARAMS = frozenset("""appname authmechanism authsource compressors connecttimeoutms directconnection heartbeatfrequencyms localthresholdms
maxidletimems maxpoolsize maxstalenessseconds minpoolsize readpreference readpreferencetags replicaset retryreads retrywrites
serverselectiontimeoutms sockettimeoutms ssl tls w""".split())
_LOGIN = re.compile(r"^([a-zA-Z][a-zA-Z0-9+.-]*://)([^/?#]*)@")
_ADDRESS = re.compile(r"(^|_)(host|hosts|uri|url|endpoint)$")


class Unopened(str):
    """What the database holds when the key does not open it. It is written back as it is."""


def _snake(name: Any) -> str:
    return re.sub(r"(?<=[a-z0-9])([A-Z])", r"_\1", str(name)).lower().replace("-", "_").replace(".", "_")


def _shown_text(name: str, value: str) -> str:
    if name == "extra_uri_params":
        return "&".join(part if part.partition("=")[0].lower() in _PARAMS else f"{part.partition('=')[0]}={HIDDEN}"
                        for part in value.strip("?&").split("&") if part)
    if name not in HARMLESS:
        return HIDDEN if value else value
    # abfss://container@account is no login
    if "://" in value and not value.lower().startswith(("abfs", "wasb")):
        base, question, _ = _LOGIN.sub(r"\1", value).partition("?")
        return base + (f"?{HIDDEN}" if question else "")
    return value.rpartition("@")[2] if _ADDRESS.search(name) and "://" not in value else value


def _leaf(name: str, value: Any) -> Any:
    if value is None or isinstance(value, bool):
        return value
    if isinstance(value, str):
        return _shown_text(name, value)
    return value if name in HARMLESS else HIDDEN


def _walk(name: str, value: Any, leaf: Callable[[str, Any], Any]) -> Any:
    if isinstance(value, dict):
        return {k: v if k in _OPEN else _walk(_snake(k), v, leaf) for k, v in value.items()}
    if isinstance(value, list):
        return [_walk(name, v, leaf) for v in value]
    return leaf(name, value)


def shown(config: Optional[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    """For answers. ``connect`` is left to connect_settings."""
    if not config:
        return config
    return {k: v if k == "connect" else HIDDEN if k == "password_encrypted" else _walk("", {k: v}, _leaf)[k] for k, v in config.items()}


def keep_hidden(stored: Optional[Dict[str, Any]], incoming: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """``incoming`` with every value that only repeats what an answer showed replaced by the stored one."""
    before, seen, out = stored or {}, shown(stored) or {}, {}
    for key, value in (incoming or {}).items():
        if key in before and value == seen[key]:
            out[key] = before[key]
        elif isinstance(value, dict) and isinstance(before.get(key), dict) and key != "connect":
            out[key] = keep_hidden(before[key], value)
        elif value == HIDDEN:
            continue
        elif key != "connect" and HIDDEN in json.dumps(value, default=str):
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"Enter {key} completely: a part of it is hidden")
        else:
            out[key] = value
    return out


def _is_sealed(value: Any) -> bool:
    return isinstance(value, str) and value.startswith((PREFIX + "gAAAA", PREFIX + "ck1."))  # as every Fernet token and every secret under a customer's key begins


def _seal(name: str, value: Any) -> Any:
    if isinstance(value, Unopened) or _leaf(name, value) == value:
        return value
    return PREFIX + encrypt_secret(json.dumps(value))


def _open(_: str, value: Any) -> Any:
    if not _is_sealed(value):
        return value
    from app.services.keys.store import KeyUnavailable  # it needs the models, which need this file
    try:
        return json.loads(decrypt_secret(value[len(PREFIX):]))
    except KeyUnavailable:  # the routes for workers refuse with the reason, see app/services/keys/store.py: require
        return Unopened(value)
    except (InvalidToken, ValueError):
        log.error("An encrypted setting cannot be opened. Was ENCRYPTION_KEY changed?")
        return Unopened(value)


def seal(config: Any) -> Any:
    if not isinstance(config, dict):
        return config
    return {k: v if k in OWN_CARE else _walk("", {k: v}, _seal)[k] for k, v in config.items()}


def unseal(config: Any) -> Any:
    if not isinstance(config, dict):
        return config
    return {k: v if k in OWN_CARE else _walk("", {k: v}, _open)[k] for k, v in config.items()}


def seal_rest(config: Any) -> Any:
    """For a row of the database of which nothing, a part or everything is encrypted already."""
    if not isinstance(config, dict):
        return config
    return seal({k: v if k in OWN_CARE else _walk("", {k: v}, lambda _, x: Unopened(x) if _is_sealed(x) else x)[k] for k, v in config.items()})


class SealedJSON(TypeDecorator):
    """JSONB whose secrets are encrypted in the database and in clear in the program. Rows from
    before this existed are read as they are. In SQL only harmless fields can be compared."""

    impl = JSONB
    cache_ok = True
    comparator_factory = JSONB.Comparator

    def process_bind_param(self, value: Any, dialect: Any) -> Any:
        return seal(value)

    def process_result_value(self, value: Any, dialect: Any) -> Any:
        return unseal(value)

    def coerce_compared_value(self, op: Any, value: Any) -> Any:
        return self.impl.coerce_compared_value(op, value)
