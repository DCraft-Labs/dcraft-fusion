"""
Iceberg destination connectivity + write-permission tester.

The catalog is opened with the settings the Go lake writers get
(``app/services/platform/upkeep_destinations.py``), so a destination that passes here is one they can
open too. They are translated to PyIceberg's names in ``iceberg_catalog.py``. All imports of
PyIceberg are lazy so the control-plane still boots without it.
"""
from __future__ import annotations

import logging

from app.config import settings
from app.services.platform.upkeep_catalogs import Unsupported, kind_of
from app.services.platform.upkeep_destinations import settings_from
from app.utils import addresses
from app.utils.iceberg_catalog import identity, load_catalog
from app.utils.public_http import BlockedAddress

log = logging.getLogger(__name__)

# Catalogs whose warehouse is not a bucket we could look at with our own keys.
_NO_BUCKET = ("polaris", "unity", "s3tables", "biglake")


def _normalize_warehouse(warehouse: str) -> str:
    if not warehouse:
        return warehouse
    if warehouse.startswith("s3a://"):
        return "s3://" + warehouse[len("s3a://"):]
    return warehouse


def _bucket_from_warehouse(warehouse: str) -> str:
    """Extract the bucket name from an s3://bucket/... warehouse URI."""
    wh = _normalize_warehouse(warehouse)
    if "://" in wh:
        return wh.split("//", 1)[1].split("/", 1)[0]
    return wh


WRITERS_KEYS = ("this destination uses the storage keys of the installation, which only the lake writers have. "
                "The first load shows whether they work")


def uses_installation_keys(dest_config: dict) -> bool:
    """The rule of ``useEnvironment`` in ``cdc-sink-go/storage.go``: our keys go only with our own catalog and storage."""
    s = settings_from(dest_config)
    own = s["own_storage"] or s["aws"].get("access_key_id") or s["aws"].get("role_arn") or s["properties"].get("s3.access-key-id")
    if not settings.LAKE_KEYS or own or s["catalog"] == "sql" or not addresses.same_server(s["uri"], settings.CATALOG_URI):
        return False
    endpoint = str(s["properties"].get("s3.endpoint") or "").rstrip("/").lower()
    return not endpoint or endpoint == settings.S3_ENDPOINT.rstrip("/").lower()


def _s3_client(dest_config: dict):
    from app.utils.iceberg_files import s3_client

    keys = identity(dest_config)
    return s3_client({**settings_from(dest_config)["properties"], "s3.region": keys["region"],
                      "s3.access-key-id": keys.get("access_key_id"), "s3.secret-access-key": keys.get("secret_access_key"),
                      "s3.session-token": keys.get("session_token")})


class CheckFailed(Exception):
    """A text of our own."""


# What a failure is called. The answer of the server is never repeated: the address was typed by a person, and
# the server behind it may be one whose answers they must not see.
_KINDS = (
    ("could not be reached in time", ("ConnectTimeout", "ReadTimeout", "Timeout", "TimeoutError", "ConnectTimeoutError", "ReadTimeoutError")),
    ("has a certificate that is not accepted", ("SSLError", "SSLCertVerificationError")),
    ("cannot be reached", ("ConnectionError", "NewConnectionError", "EndpointConnectionError", "ConnectionRefusedError", "OperationalError",
                           "ConnectionClosedError", "MaxRetryError")),
    ("does not accept the sign-in", ("UnauthorizedError", "OAuthError", "AuthorizationExpiredError", "NoCredentialsError", "RefreshError")),
    ("does not allow this", ("ForbiddenError",)),
    ("does not have what was asked for", ("NoSuchTableError", "NoSuchNamespaceError", "FileNotFoundError", "NotFoundException")),
)
_STATUS = {401: "does not accept the sign-in", 403: "does not allow this", 404: "does not have what was asked for"}


def causes(exc: BaseException) -> list:
    """The error and what it came from. botocore keeps the first error in ``kwargs``."""
    chain, seen = exc, []
    while chain is not None and chain not in seen and len(seen) < 10:
        seen.append(chain)
        chain = getattr(chain, "kwargs", {}).get("error") or chain.__cause__ or chain.__context__
    return seen


def reason(exc: BaseException, what: str = "The catalog") -> str:
    """Why a check failed, in our own words."""
    seen = causes(exc)
    for e in seen:
        if isinstance(e, (BlockedAddress, Unsupported, CheckFailed)):
            return str(e)
    log.warning("lake check failed: %s", " < ".join(type(e).__name__ for e in seen))
    for e in seen:
        status = (getattr(e, "response", None) or {}).get("ResponseMetadata", {}).get("HTTPStatusCode") \
            if isinstance(getattr(e, "response", None), dict) else None
        if status in _STATUS:
            return f"{what} {_STATUS[status]}"
        for text, names in _KINDS:
            if any(c.__name__ in names for c in type(e).__mro__):
                return f"{what} {text}"
    return f"{what} gave an answer that cannot be used. Check the address and the settings"


# ─── Public test API ──────────────────────────────────────────────────────────
def test_iceberg_connection(dest_config: dict) -> dict:
    """Real Iceberg connection test.

    Returns a structured dict::

        {
          "ok": bool,                  # overall
          "catalog_reachable": bool,
          "warehouse_reachable": bool,
          "auth_ok": bool,
          "error": str | None,
          "checks": [
            {"label": str, "ok": bool, "message": str | None},
            ...
          ],
        }

    The endpoint wraps this in a 200 response even on failure so the UI can
    render per-check status (the frontend reads ``checks``).
    """
    checks: list[dict] = []
    catalog_ok = False
    warehouse_ok = False
    auth_ok = False

    # Check 1: load catalog + list namespaces (validates catalog URI + creds)
    try:
        catalog = load_catalog(dest_config)
        namespaces = catalog.list_namespaces()
        catalog_ok = True
        auth_ok = True  # if list_namespaces succeeded, catalog auth worked
        checks.append({
            "label": "Resolve Iceberg catalog",
            "ok": True,
            "message": f"the catalog answers and has {len(namespaces)} namespace(s)",
        })
    except Exception as exc:
        checks.append({
            "label": "Resolve Iceberg catalog",
            "ok": False,
            "message": reason(exc),
        })
        return {
            "ok": False,
            "catalog_reachable": False,
            "warehouse_reachable": False,
            "auth_ok": False,
            "error": checks[-1]["message"],
            "checks": checks,
        }

    # Check 2: namespace exists (if configured)
    ns = dest_config.get("namespace", "default")
    ns_ok = False
    try:
        existing = [n[0] if isinstance(n, tuple) else n for n in namespaces]
        if ns in existing or not existing:
            ns_ok = True
            checks.append({"label": "List namespace", "ok": True, "message": f"namespace '{ns}' accessible"})
        else:
            checks.append({"label": "List namespace", "ok": True, "message": f"namespace '{ns}' not yet present (will be created on first write)"})
    except Exception as exc:
        checks.append({"label": "List namespace", "ok": False, "message": reason(exc)})

    # Check 3: S3 HeadBucket on the warehouse bucket (validates S3 creds + endpoint)
    try:
        if kind_of(dest_config) in _NO_BUCKET or dest_config.get("storage_access") == "catalog":
            warehouse_ok = True
            checks.append({"label": "Storage", "ok": True,
                           "message": "the catalog decides where files go; the write check tests access to them"})
        elif uses_installation_keys(dest_config):
            warehouse_ok = True
            checks.append({"label": "Storage", "ok": True, "message": WRITERS_KEYS})
        else:
            bucket = _bucket_from_warehouse(dest_config.get("warehouse", ""))
            if bucket:
                _s3_client(dest_config).head_bucket(Bucket=bucket)
                warehouse_ok = True
                checks.append({"label": "S3 HeadBucket / warehouse prefix", "ok": True, "message": f"HeadBucket {bucket} ok"})
            else:
                checks.append({"label": "S3 HeadBucket / warehouse prefix", "ok": False, "message": "warehouse not configured"})
    except Exception as exc:
        checks.append({"label": "S3 HeadBucket / warehouse prefix", "ok": False, "message": reason(exc, "The storage")})

    overall_ok = catalog_ok and warehouse_ok
    return {
        "ok": overall_ok,
        "catalog_reachable": catalog_ok,
        "warehouse_reachable": warehouse_ok,
        "auth_ok": auth_ok,
        "error": None if overall_ok else "one or more checks failed (see checks)",
        "checks": checks,
    }


def test_iceberg_write(dest_config: dict) -> dict:
    """Real Iceberg write-permission test.

    Creates a throwaway namespace + table, appends one row, deletes it, then
    drops the table + namespace. Returns::

        {
          "ok": bool,
          "can_write": bool,
          "can_create_table": bool,
          "can_insert": bool,
          "can_delete": bool,
          "error": str | None,
          "checks": [...],
        }
    """
    import pyarrow as pa

    checks: list[dict] = []
    can_create_table = False
    can_insert = False
    can_delete = False

    # S3 Tables does not take names that begin with an underscore.
    test_ns = "dcraft_connection_test"
    test_table = "dcraft_write_check"
    catalog = None
    table = None

    try:
        catalog = load_catalog(dest_config)
    except Exception as exc:
        checks.append({"label": "Load catalog", "ok": False, "message": reason(exc)})
        return {
            "ok": False,
            "can_write": False,
            "can_create_table": False,
            "can_insert": False,
            "can_delete": False,
            "error": checks[-1]["message"],
            "checks": checks,
        }

    # Create test namespace
    try:
        from pyiceberg.exceptions import NamespaceAlreadyExistsError, NoSuchNamespaceError
        try:
            catalog.create_namespace(test_ns)
            checks.append({"label": "Create test namespace", "ok": True, "message": f"created {test_ns}"})
        except NamespaceAlreadyExistsError:
            checks.append({"label": "Create test namespace", "ok": True, "message": f"{test_ns} already exists"})
    except Exception as exc:
        checks.append({"label": "Create test namespace", "ok": False, "message": reason(exc)})
        return _write_result(False, can_create_table, can_insert, can_delete, f"namespace create failed: {reason(exc)}", checks)

    # Create test table + append + delete + drop
    try:
        from pyiceberg.exceptions import NoSuchTableError
        try:
            table = catalog.load_table(f"{test_ns}.{test_table}")
        except NoSuchTableError:
            schema = pa.schema([("id", pa.int64())])
            table = catalog.create_table(
                identifier=f"{test_ns}.{test_table}",
                schema=schema,
            )
            can_create_table = True
            checks.append({"label": "Create test table", "ok": True, "message": f"created {test_ns}.{test_table}"})
    except Exception as exc:
        checks.append({"label": "Create test table", "ok": False, "message": reason(exc)})
        _cleanup_namespace(catalog, test_ns, checks)
        return _write_result(False, can_create_table, can_insert, can_delete, f"table create failed: {reason(exc)}", checks)

    if uses_installation_keys(dest_config):
        checks.append({"label": "Insert test row", "ok": True, "message": f"not tested: {WRITERS_KEYS}"})
        _cleanup_table_and_namespace(catalog, test_ns, test_table, checks)
        return {**_write_result(True, can_create_table, False, False, None, checks), "ok": True}

    # The encryption chosen for the destination
    encryption = settings_from(dest_config)["encryption"]
    if encryption:
        try:
            _check_encryption(dest_config, table.location(), encryption)
            checks.append({"label": "Server-side encryption", "ok": True, "message": "the storage encrypts files as asked"})
        except Exception as exc:
            checks.append({"label": "Server-side encryption", "ok": False, "message": reason(exc)})
            _cleanup_table_and_namespace(catalog, test_ns, test_table, checks)
            return _write_result(False, can_create_table, can_insert, can_delete,
                                 f"the storage does not encrypt files as asked: {reason(exc)}", checks)

    # Insert one row
    try:
        row = pa.table({"id": pa.array([1], type=pa.int64())})
        table.append(row)
        can_insert = True
        checks.append({"label": "Insert test row", "ok": True, "message": "appended 1 row"})
    except Exception as exc:
        why = reason(exc, "The catalog or the storage")
        checks.append({"label": "Insert test row", "ok": False, "message": why})
        _cleanup_table_and_namespace(catalog, test_ns, test_table, checks)
        return _write_result(False, can_create_table, can_insert, can_delete, f"insert failed: {why}", checks)

    # Delete the row
    try:
        from pyiceberg.expressions import In
        table.delete(In("id", [1]))
        can_delete = True
        checks.append({"label": "Delete test row", "ok": True, "message": "deleted 1 row"})
    except Exception as exc:
        checks.append({"label": "Delete test row", "ok": False, "message": reason(exc)})

    # Drop table + namespace
    _cleanup_table_and_namespace(catalog, test_ns, test_table, checks)

    can_write = can_create_table and can_insert
    overall_ok = can_write
    return {
        "ok": overall_ok,
        "can_write": can_write,
        "can_create_table": can_create_table,
        "can_insert": can_insert,
        "can_delete": can_delete,
        "error": None if overall_ok else "write check failed (see checks)",
        "checks": checks,
    }


def _check_encryption(dest_config: dict, location: str, encryption: dict) -> None:
    """PyIceberg cannot ask for encryption, so one small file is written and removed without it."""
    if encryption["type"] != "sse-s3" and not encryption.get("kms_key_id"):
        raise CheckFailed("the id of the KMS key is missing")
    want = {"sse-s3": "AES256", "sse-kms": "aws:kms", "dsse-kms": "aws:kms:dsse"}[encryption["type"]]
    bucket, _, folder = _normalize_warehouse(location).split("//", 1)[1].partition("/")
    key = f"{folder.rstrip('/')}/dcraft-encryption-check"
    client = _s3_client(dest_config)
    extra = {"SSEKMSKeyId": encryption["kms_key_id"]} if encryption.get("kms_key_id") else {}
    try:
        got = client.put_object(Bucket=bucket, Key=key, Body=b"check", ServerSideEncryption=want, **extra)
        if got.get("ServerSideEncryption") != want:
            raise CheckFailed("the storage took the file but did not confirm the encryption")
    finally:
        client.delete_object(Bucket=bucket, Key=key)


def _cleanup_table_and_namespace(catalog, ns: str, table_name: str, checks: list) -> None:
    _cleanup_table(catalog, ns, table_name, checks)
    _cleanup_namespace(catalog, ns, checks)


def _cleanup_table(catalog, ns: str, table_name: str, checks: list) -> None:
    try:
        try:
            catalog.purge_table(f"{ns}.{table_name}")  # S3 Tables only drops tables together with their files
        except Exception:  # not every catalog can purge
            catalog.drop_table(f"{ns}.{table_name}")
        checks.append({"label": "Drop test table", "ok": True, "message": f"dropped {ns}.{table_name}"})
    except Exception as exc:
        checks.append({"label": "Drop test table", "ok": False, "message": reason(exc)})


def _cleanup_namespace(catalog, ns: str, checks: list) -> None:
    try:
        from pyiceberg.exceptions import NamespaceNotEmptyError
        catalog.drop_namespace(ns)
        checks.append({"label": "Drop test namespace", "ok": True, "message": f"dropped {ns}"})
    except NamespaceNotEmptyError:
        checks.append({"label": "Drop test namespace", "ok": True, "message": f"{ns} not empty (left in place)"})
    except Exception as exc:
        checks.append({"label": "Drop test namespace", "ok": False, "message": reason(exc)})


def _write_result(ok, can_create_table, can_insert, can_delete, error, checks) -> dict:
    return {
        "ok": ok,
        "can_write": ok,
        "can_create_table": can_create_table,
        "can_insert": can_insert,
        "can_delete": can_delete,
        "error": error,
        "checks": checks,
    }

