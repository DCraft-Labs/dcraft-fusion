"""Checks of a destination (tunnel, connection, write access) and its live figures."""

import time
from contextlib import contextmanager
from datetime import datetime, timezone
from typing import Optional
from uuid import UUID

from fastapi import APIRouter, Depends
from sqlalchemy.orm import Session

from app.api.destinations import _get_destination_by_id
from app.auth.dependencies import get_current_user, require_any_permission
from app.auth.outside_calls import one_of_few
from app.database import get_db
from app.models.auth import User
from app.models.connection import Connection
from app.models.source_destination import Destination
from app.schemas.destination import ConnectionTestRequest, ConnectionTestResponse, DestinationStats
from app.services import sink_stats
from app.services.audit_log import record_audit
from app.services.platform import moved_login
from app.utils import db_tls
from app.utils.db_tester import direct_address

router = APIRouter()
# For everything that opens a connection to a server outside.
may_connect = require_any_permission(["destinations:create", "destinations:update"])


class NotADatabase(Exception):
    """With the reason, for people."""


def _decrypt_password(encrypted_password: str) -> str:
    """Decrypt password from Fernet ciphertext (also handles legacy stub format)."""
    from app.utils.crypto import decrypt_secret
    return decrypt_secret(encrypted_password)


def _maybe_activate_destination(destination: Destination, db: Session) -> bool:
    """
    Auto-activate a destination if all readiness criteria are met:
    1. Connection test has passed
    2. Write permissions validated (stored in connection_config.write_permissions_validated)
    Returns True if status was changed to active.
    """
    if destination.status != "draft":
        return False

    connection_ok = destination.connection_test_status == "success"

    conn_config = destination.connection_config if isinstance(destination.connection_config, dict) else {}
    write_perms_ok = conn_config.get("write_permissions_validated", False)

    if connection_ok and write_perms_ok:
        destination.status = "active"
        destination.updated_at = datetime.now(timezone.utc)
        db.flush()
        return True
    return False


def _settings(destination: Destination, override_params: Optional[dict] = None) -> dict:
    return {**(destination.connection_config or {}), **(override_params or {})}


@contextmanager
def _open(destination: Destination, override_params: Optional[dict] = None):
    """The database, reached as its writers reach it: directly, and with the TLS settings of the destination."""
    kind = ((destination.connector_definition.connector_type if destination.connector_definition else "") or "").lower()
    if "postgres" not in kind:
        raise NotADatabase(f"{kind or 'This connector'} is not supported as a destination")
    import psycopg2

    config = _settings(destination, override_params)
    password = config.get("password") or ""
    if not password and config.get("password_encrypted"):
        password = _decrypt_password(config["password_encrypted"])
    with db_tls.postgres(config.get("ssl_enabled"), config.get("ssl_config")) as tls:
        conn = psycopg2.connect(**direct_address(config.get("host") or "", int(config.get("port") or 5432)),
                                dbname=config.get("database_name") or config.get("database") or config.get("dbname") or "",
                                user=config.get("username") or config.get("user") or "", password=password, connect_timeout=10, **tls)
        try:
            yield conn
        finally:
            conn.close()


def _test_database_connection(
    destination: Destination,
    override_params: Optional[dict] = None,
) -> tuple[bool, str, Optional[int]]:
    """Returns: (success, message, latency_ms)"""
    start = time.time()
    try:
        with _open(destination, override_params):
            pass
        return True, "Connection successful", int((time.time() - start) * 1000)
    except NotADatabase as exc:
        return False, str(exc), None
    except Exception as exc:
        return False, f"Connection failed: {exc}", int((time.time() - start) * 1000)


def _validate_write_permissions(destination: Destination) -> tuple[bool, str]:
    try:
        with _open(destination) as conn:
            with conn.cursor() as cur:
                cur.execute("SET statement_timeout = '30s'")
                cur.execute("CREATE TABLE IF NOT EXISTS _fusion_write_probe (id INT)")
                cur.execute("INSERT INTO _fusion_write_probe VALUES (1)")
                cur.execute("DROP TABLE _fusion_write_probe")
            conn.rollback()
        return True, "Write permissions validated"
    except NotADatabase as exc:
        return False, str(exc)
    except Exception as exc:
        return False, f"Write permission check failed: {exc}"


# ===========================
# Connection Testing
# ===========================

@router.post("/{destination_id}/test-connection", response_model=ConnectionTestResponse, dependencies=[Depends(one_of_few)])
def test_destination_connection(
    destination_id: UUID,
    test_params: Optional[ConnectionTestRequest] = None,
    db: Session = Depends(get_db),
    current_user: User = Depends(may_connect),
):
    """
    Test destination connectivity
    
    Can provide override parameters for testing without saving them.
    """
    destination = _get_destination_by_id(db, destination_id, current_user)

    # Build test parameters
    override_params = None
    if test_params:
        override_params = test_params.model_dump(exclude_unset=True)
        if not moved_login.given(override_params.get("password")):
            override_params.pop("password", None)
        stored = destination.connection_config or {}
        moved_login.require_for_destination(stored, {**stored, **override_params}, override_params)

    connector_type = ""
    if destination.connector_definition:
        connector_type = (destination.connector_definition.connector_type or "").lower()

    # Iceberg has a real multi-check tester (catalog + namespace + S3 HeadBucket)
    # that returns a per-check breakdown the frontend renders as a checklist.
    if "iceberg" in connector_type:
        from app.utils.iceberg_tester import test_iceberg_connection

        config = destination.connection_config or {}
        if override_params:
            config = {**config, **override_params}
        start = time.time()
        result = test_iceberg_connection(config)
        latency_ms = int((time.time() - start) * 1000)
        success = bool(result.get("ok"))
        message = result.get("error") or ("Connection successful" if success else "Connection failed")

        if not override_params:
            destination.connection_test_status = "success" if success else "failed"
            destination.connection_test_error = None if success else message
            destination.connection_test_at = datetime.now(timezone.utc)
            _maybe_activate_destination(destination, db)
            db.commit()

        record_audit(
            db,
            "destination.test",
            user=current_user,
            resource_type="destination",
            resource_id=str(destination.destination_id),
            status="success" if success else "failure",
            details={"message": message, "latency_ms": latency_ms, "checks": result.get("checks")},
        )

        return ConnectionTestResponse(
            status="success" if success else "failed",
            message=message,
            error_details=None if success else message,
            connection_test_at=datetime.now(timezone.utc),
            latency_ms=latency_ms,
            checks=result.get("checks"),
            catalog_reachable=result.get("catalog_reachable"),
            warehouse_reachable=result.get("warehouse_reachable"),
            auth_ok=result.get("auth_ok"),
        )

    # Test connection
    success, message, latency_ms = _test_database_connection(destination, override_params)

    # Update destination if test used actual credentials (no override)
    if not override_params:
        destination.connection_test_status = "success" if success else "failed"
        destination.connection_test_error = None if success else message
        destination.connection_test_at = datetime.now(timezone.utc)
        _maybe_activate_destination(destination, db)
        db.commit()

    record_audit(
        db,
        "destination.test",
        user=current_user,
        resource_type="destination",
        resource_id=str(destination.destination_id),
        status="success" if success else "failure",
        details={"message": message, "latency_ms": latency_ms},
    )

    return ConnectionTestResponse(
        status="success" if success else "failed",
        message=message,
        error_details=None if success else message,
        connection_test_at=datetime.now(timezone.utc),
        latency_ms=latency_ms,
    )


@router.post("/{destination_id}/validate-write-permissions", response_model=dict, dependencies=[Depends(one_of_few)])
def validate_write_permissions(
    destination_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(may_connect),
):
    """
    Validate destination has write permissions
    
    Checks if the destination credentials can:
    - Create tables (if required)
    - Insert data
    - Update data (for upsert mode)
    """
    destination = _get_destination_by_id(db, destination_id, current_user)

    connector_type = ""
    if destination.connector_definition:
        connector_type = (destination.connector_definition.connector_type or "").lower()

    # Iceberg has a real write-permission tester that creates a throwaway
    # namespace + table, appends a row, deletes it, then drops both.
    if "iceberg" in connector_type:
        from app.utils.iceberg_tester import test_iceberg_write

        config = destination.connection_config or {}
        result = test_iceberg_write(config)
        success = bool(result.get("ok"))

        if success:
            if not destination.connection_config:
                destination.connection_config = {}
            destination.connection_config = {**destination.connection_config, "write_permissions_validated": True}
            _maybe_activate_destination(destination, db)
            db.commit()

        return {
            "destination_id": destination_id,
            "has_write_permissions": success,
            "ok": success,
            "can_write": result.get("can_write"),
            "can_create_table": result.get("can_create_table"),
            "can_insert": result.get("can_insert"),
            "can_delete": result.get("can_delete"),
            "message": result.get("error") or ("Write permissions validated" if success else "Write permission check failed"),
            "error": result.get("error"),
            "checks": result.get("checks"),
            "validated_at": datetime.now(timezone.utc),
        }

    success, message = _validate_write_permissions(destination)
    
    # Store result in connection_config so auto-activate can check it
    if success:
        if not destination.connection_config:
            destination.connection_config = {}
        destination.connection_config = {**destination.connection_config, "write_permissions_validated": True}
        _maybe_activate_destination(destination, db)
        db.commit()
    
    return {
        "destination_id": destination_id,
        "has_write_permissions": success,
        "message": message,
        "validated_at": datetime.now(timezone.utc),
    }


# ===========================
# Statistics
# ===========================

@router.get("/{destination_id}/stats", response_model=DestinationStats)
async def get_destination_stats(
    destination_id: UUID,
    db: Session = Depends(get_db),
    current_user: User = Depends(get_current_user),
):
    """
    Get destination usage statistics
    
    Returns connection count, sync statistics, and performance metrics.
    """
    destination = _get_destination_by_id(db, destination_id, current_user)

    # Count connections
    total_connections = db.query(Connection).filter(
        Connection.destination_id == destination_id,
        Connection.is_deleted == False,
    ).count()

    active_connections = db.query(Connection).filter(
        Connection.destination_id == destination_id,
        Connection.status == "active",
        Connection.is_deleted == False,
    ).count()

    connection_ids = [row.connection_id for row in db.query(Connection.connection_id).filter(
        Connection.destination_id == destination_id,
        Connection.is_deleted == False,
    )]
    changes_applied, last_commit_at = sink_stats.totals(connection_ids)

    return DestinationStats(
        destination_id=destination_id,
        destination_name=destination.destination_name,
        total_connections=total_connections,
        active_connections=active_connections,
        changes_applied=changes_applied,
        last_commit_at=last_commit_at,
    )
