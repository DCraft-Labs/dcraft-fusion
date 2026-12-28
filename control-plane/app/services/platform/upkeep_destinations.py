"""Turns a destination row into the settings the Go lake writers open a catalog with.

The result holds passwords, so it is returned only by routes guarded by ``worker_token``
and must never be logged or stored.
"""
from __future__ import annotations

import re
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.config import settings
from app.models.connection import Connection, Stream
from app.models.platform import TableRule
from app.models.source_destination import Destination
from app.services.platform import upkeep_catalogs as catalogs
from app.services.platform.upkeep_catalogs import NO_IDENTITY, Unsupported, address, clean

_REGION = re.compile(r"[A-Za-z0-9_-]{1,63}")


def _aws(cfg: Dict[str, Any]) -> Dict[str, str]:
    mode = str(cfg.get("auth_mode") or "access_key").lower()
    out: Dict[str, Any] = {"region": cfg.get("aws_region") or cfg.get("s3_region") or cfg.get("glue_region")}
    if mode in ("access_key", "static", "sts_assume"):
        out["access_key_id"] = cfg.get("aws_access_key_id") or cfg.get("s3_access_key_id")
        out["secret_access_key"] = cfg.get("aws_secret_access_key") or cfg.get("s3_secret_access_key")
        out["session_token"] = cfg.get("aws_session_token") or cfg.get("s3_session_token")
    elif mode != "irsa":
        raise Unsupported(f"auth_mode '{mode}' is not supported")
    if not settings.LAKE_OWN_IDENTITY and (mode == "irsa" or (mode == "sts_assume" and not out["access_key_id"])):
        raise Unsupported(NO_IDENTITY)
    if mode == "sts_assume":
        if not cfg.get("target_role_arn"):
            raise Unsupported("auth_mode 'sts_assume' needs target_role_arn")
        out["role_arn"] = cfg["target_role_arn"]
        out["external_id"] = cfg.get("external_id")
        out["role_session_name"] = cfg.get("role_session_name")
    elif mode == "irsa":
        out["role_arn"] = cfg.get("service_account_role_arn")
    return clean(out)


def _checked(cfg: Dict[str, Any]) -> None:
    """Addresses that people typed, and names that become part of one."""
    for key, what in (("s3_endpoint", "Storage"), ("s3_proxy_uri", "Proxy of the storage"), ("glue_endpoint", "Glue")):
        if cfg.get(key):
            address(what, cfg[key])
    for key in ("aws_region", "s3_region", "glue_region"):
        if cfg.get(key) and not _REGION.fullmatch(str(cfg[key])):
            raise Unsupported(f"{key} is not the name of a region")


def _storage(cfg: Dict[str, Any]) -> Dict[str, str]:
    out: Dict[str, Any] = {
        "s3.endpoint": cfg.get("s3_endpoint"),
        "s3.region": cfg.get("s3_region") or cfg.get("aws_region"),
        "s3.proxy-uri": cfg.get("s3_proxy_uri"),
        "s3.connect-timeout": cfg.get("s3_connect_timeout"),
    }
    if cfg.get("s3_force_virtual_addressing"):
        out["s3.force-virtual-addressing"] = "true"
    elif cfg.get("s3_path_style"):
        out["s3.force-virtual-addressing"] = "false"
    if cfg.get("s3_compat_mode"):
        out["s3.compat-mode"] = "true"
    if cfg.get("same_creds_for_catalog_and_s3") is False:
        out["s3.access-key-id"] = cfg.get("s3_access_key_id")
        out["s3.secret-access-key"] = cfg.get("s3_secret_access_key")
        out["s3.session-token"] = cfg.get("s3_session_token")
    return clean(out)


def _encryption(kind: str, cfg: Dict[str, Any]) -> Dict[str, str]:
    """Server-side encryption that every file must get. A storage that cannot do it is refused, not ignored."""
    chosen = str(cfg.get("sse_type") or "none").lower()
    if chosen == "none":
        return {}
    if kind in ("s3tables", "unity", "biglake"):
        raise Unsupported(f"{catalogs.CATALOGS[kind].label} decides itself how files are encrypted. Set the encryption "
                          "there and choose none in the destination")
    if chosen not in ("sse-s3", "sse-kms", "dsse-kms"):
        raise Unsupported(f"sse_type '{chosen}' is not known. Use sse-s3, sse-kms or dsse-kms")
    key = str(cfg.get("sse_kms_key_id") or "")
    if chosen != "sse-s3" and not key:
        raise Unsupported(f"{chosen} needs the id of a KMS key (sse_kms_key_id)")
    return {"type": chosen, **({"kms_key_id": key} if chosen != "sse-s3" else {})}


def _table_properties(cfg: Dict[str, Any]) -> Dict[str, str]:
    """For new tables. What the destination does not say is left to the catalog."""
    names = {"object_storage_enabled": "write.object-storage.enabled",
             "partitioned_paths": "write.object-storage.partitioned-paths",
             "write_metadata_delete_after_commit": "write.metadata.delete-after-commit.enabled"}
    return {name: str(bool(cfg[k])).lower() for k, name in names.items() if cfg.get(k) is not None}


def settings_of(dest: Destination) -> Dict[str, Any]:
    return {"destination_id": str(dest.destination_id), "bank_id": str(dest.bank_id) if dest.bank_id else None,
            **settings_from(dest.connection_config or {})}


def settings_from(cfg: Dict[str, Any]) -> Dict[str, Any]:
    kind = catalogs.kind_of(cfg)
    _checked(cfg)
    out: Dict[str, Any] = {
        "catalog": kind, "name": cfg.get("catalog_name") or "fusion_cdc", "namespace": cfg.get("namespace") or "",
        "uri": "", "warehouse": str(cfg.get("warehouse") or "").replace("s3a://", "s3://", 1),
        "aws": {}, "properties": {}, "own_identity": settings.LAKE_OWN_IDENTITY,
        "own_storage": catalogs.CATALOGS[kind].own_storage or cfg.get("storage_access") == "catalog",
    }
    if kind not in ("unity", "biglake"):
        out["aws"] = _aws(cfg)
    if kind != "s3tables" and not out["own_storage"]:
        out["properties"] = _storage(cfg)
    if kind == "glue":
        out["properties"].update(clean({
            "glue.region": cfg.get("glue_region") or out["aws"].get("region"),
            "glue.endpoint": cfg.get("glue_endpoint"), "glue.id": cfg.get("glue_account_id"),
            "glue.skip-archive": "false" if cfg.get("glue_skip_archive") is False else "true",
        }))
    elif kind in ("s3tables", "unity", "biglake", "sql"):
        getattr(catalogs, kind)(cfg, out)
    else:
        if cfg.get("storage_access") == "catalog" and not cfg.get("rest_sigv4"):
            out["aws"] = {}  # the catalog hands out short-lived storage keys
        catalogs.rest(kind, cfg, out)
    out.update(catalogs.format_of(kind, cfg))
    out["compression"] = cfg.get("parquet_compression") or "zstd"
    out["encryption"] = _encryption(kind, cfg)
    out["table_properties"] = _table_properties(cfg)
    return out


def find_destination(db: Session, destination_id: UUID) -> Optional[Destination]:
    return (db.query(Destination).filter(Destination.destination_id == destination_id,
                                         Destination.is_deleted.is_(False)).first())


def of_connection(db: Session, connection_id: UUID) -> Optional[Destination]:
    row = (db.query(Connection.destination_id)
           .filter(Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).first())
    return find_destination(db, row[0]) if row else None


def shared_tables(db: Session, connection_id: UUID) -> List[str]:
    """Lake tables of a connection that other connections write to as well, in lower case. A reload
    of one connection must not remove the others' rows. Streams that are switched off count too:
    their rows are still in the table."""
    own = db.query(Connection).filter(Connection.connection_id == connection_id).first()
    home = find_destination(db, own.destination_id) if own else None
    if home is None:
        return []
    from app.services.platform import lake_place  # it uses this module

    rows = (db.query(Stream, Connection, Destination)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)).all()
    here, places = lake_place.of(home), {}
    mine, others = set(), set()
    for stream, conn, dest in rows:
        if conn.connection_id == connection_id:
            mine.add(_lake_name(stream, dest))
            continue
        if dest.destination_id not in places:
            places[dest.destination_id] = dest.destination_id == home.destination_id or (
                is_lake(dest) and lake_place.same(lake_place.of(dest), here))
        if places[dest.destination_id]:
            others.add(_lake_name(stream, dest))
    return sorted(mine & others)


def _lake_name(stream: Stream, dest: Destination) -> str:
    # Same order as the capture side uses to choose the lake schema.
    schema = stream.destination_schema_name or (dest.connection_config or {}).get("namespace") or "dw"
    return f"{schema}.{stream.destination_table_name or stream.source_table_name}".lower()


def is_lake(dest: Destination) -> bool:
    kind = dest.connector_definition.connector_type if dest.connector_definition else ""
    return kind == "iceberg" or bool((dest.connection_config or {}).get("catalog_type"))


def lake_tables(db: Session, bank_id: Optional[UUID]) -> Dict[str, Dict[str, Any]]:
    """Tables the customer copies into a lake: ``{table_ref: {destination_id, connection_id}}``."""
    rows = (db.query(Stream, Connection, Destination)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Stream.is_enabled.is_(True), Connection.is_deleted.is_(False), Destination.is_deleted.is_(False),
                    Connection.bank_id.is_(None) if bank_id is None else Connection.bank_id == bank_id).all())
    out: Dict[str, Dict[str, Any]] = {}
    for stream, conn, dest in rows:
        if not is_lake(dest):
            continue
        out.setdefault(_lake_name(stream, dest), {"destination_id": dest.destination_id, "connection_id": conn.connection_id})
    return out


def place_of(rule: TableRule, known: Dict[str, Dict[str, Any]], db: Session) -> Dict[str, Any]:
    """Where a rule's table lives. The rule itself wins, then its connection, then the streams."""
    found = known.get(rule.table_ref, {})
    destination_id = rule.destination_id
    if destination_id is None and rule.connection_id is not None:
        row = db.query(Connection.destination_id).filter(Connection.connection_id == rule.connection_id).first()
        destination_id = row[0] if row else None
    return {"destination_id": destination_id or found.get("destination_id"),
            "connection_id": rule.connection_id or found.get("connection_id")}
