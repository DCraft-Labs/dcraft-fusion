#!/usr/bin/env python3
"""End-to-end test: MySQL -> Fusion CDC -> Iceberg (Nessie + MinIO) on kind.

Drives the public control-plane API exactly like an operator would, then
asserts on the data that actually landed in Iceberg (not on API status
fields), because "status: completed" with zero rows has happened before.

Phases:
  1. platform  - health endpoints, admin login, seeded connector definitions
  2. pipeline  - create MySQL source + Iceberg destination + connection, activate
  3. initial   - initial load lands every seeded MySQL row in Iceberg
  4. cdc       - inserts / updates / deletes made after activation are applied

Stdlib only (runs on a bare runner). Requires kubectl pointed at the cluster
and a port-forward to the CDC control-plane (default http://127.0.0.1:18000).
"""
from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

NS = os.environ.get("E2E_NAMESPACE", "dcraft-local")
API = os.environ.get("E2E_CDC_API", "http://127.0.0.1:18000")
VERIFY_IMAGE = os.environ.get(
    "E2E_VERIFY_IMAGE", "ghcr.io/dcraft-labs/fusion-cdc-transform-worker:1.6.0"
)
SEED_ROWS = int(os.environ.get("E2E_SEED_ROWS", "5000"))
CDC_INSERTS = 250
CDC_UPDATES = 50
CDC_DELETES = 10

DEST_NAMESPACE = "e2e"
DEST_TABLE = "customers"

ICEBERG_CONFIG = {
    "catalog_type": "rest",
    "catalog_name": "fusion_cdc",
    "namespace": DEST_NAMESPACE,
    "catalog_uri": "http://nessie:19120/iceberg",
    "nessie_ref": "main",
    "warehouse": "s3://icebergwarehouse/",
    "s3_endpoint": "http://minio:9000",
    "s3_access_key_id": "minioadmin",
    "s3_secret_access_key": "minioadmin",
    "s3_region": "us-east-1",
    "s3_path_style": True,
    "auth_mode": "static",
    "format_version": 2,
    "parquet_compression": "zstd",
    "object_storage_enabled": True,
    "partitioned_paths": True,
    "cdc_apply_strategy": "upsert",
}

RESULTS: list[tuple[str, bool, str]] = []


def log(msg: str) -> None:
    print(f"[{time.strftime('%H:%M:%S')}] {msg}", flush=True)


def record(phase: str, ok: bool, detail: str) -> None:
    RESULTS.append((phase, ok, detail))
    log(f"{'PASS' if ok else 'FAIL'} [{phase}] {detail}")


class ApiError(RuntimeError):
    pass


def http(method: str, path: str, body=None, token: str | None = None, ok=(200, 201, 202, 204)):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(f"{API}{path}", data=data, method=method)
    req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=60) as resp:
            raw = resp.read().decode() or "null"
            status = resp.status
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode(errors="replace")
        status = exc.code
    except urllib.error.URLError as exc:
        raise ApiError(f"{method} {path} -> {exc}") from exc
    if status not in ok:
        raise ApiError(f"{method} {path} -> HTTP {status}: {raw[:2000]}")
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        return raw


def items(payload) -> list:
    if isinstance(payload, list):
        return payload
    if isinstance(payload, dict):
        for key in ("items", "data", "results", "connector_definitions", "sources",
                    "destinations", "connections"):
            if isinstance(payload.get(key), list):
                return payload[key]
        for value in payload.values():
            if isinstance(value, list):
                return value
    return []


def kubectl(*args: str, input_text: str | None = None, check: bool = True) -> str:
    proc = subprocess.run(
        ["kubectl", "-n", NS, *args], input=input_text, capture_output=True, text=True
    )
    if check and proc.returncode != 0:
        raise RuntimeError(f"kubectl {' '.join(args)} failed: {proc.stderr.strip()}")
    return proc.stdout


def mysql(sql: str) -> str:
    # mysqld's socket is /var/lib/mysql/mysql.sock but the client defaults to
    # /var/run/mysqld/mysqld.sock, so connect over TCP.
    return kubectl(
        "exec", "-i", "deploy/mysql-source", "--",
        "mysql", "-h127.0.0.1", "-uroot", "-proot", "-N", "-B", "test",
        input_text=sql,
    )


VERIFY_SCRIPT = r"""
import json, os
from pyiceberg.catalog import load_catalog
props = {
    "type": "rest",
    "uri": "http://nessie:19120/iceberg",
    "warehouse": "s3://icebergwarehouse/",
    "s3.endpoint": "http://minio:9000",
    "s3.access-key-id": "minioadmin",
    "s3.secret-access-key": "minioadmin",
    "s3.region": "us-east-1",
    "s3.path-style-access": "true",
}
out = {"tables": [], "rows": None, "us_rows": None, "error": None}
try:
    cat = load_catalog("e2e", **props)
    for ns in cat.list_namespaces():
        for ident in cat.list_tables(ns):
            out["tables"].append(".".join(ident))
    target = os.environ["TARGET_TABLE"]
    match = [t for t in out["tables"] if t.split(".")[-1] == target]
    if match:
        arrow = cat.load_table(match[0]).scan().to_arrow()
        out["table"] = match[0]
        out["rows"] = arrow.num_rows
        if "country" in arrow.column_names:
            out["us_rows"] = sum(1 for c in arrow.column("country").to_pylist() if c == "US")
except Exception as exc:
    out["error"] = f"{type(exc).__name__}: {exc}"
print("E2E_RESULT " + json.dumps(out))
"""


def iceberg_state() -> dict:
    name = f"iceberg-verify-{int(time.time())}"
    proc = subprocess.run(
        ["kubectl", "-n", NS, "run", name, "--rm", "-i", "--quiet",
         "--restart=Never", f"--image={VERIFY_IMAGE}",
         f"--env=TARGET_TABLE={DEST_TABLE}",
         "--overrides", json.dumps({"spec": {"containers": [{
             "name": name, "image": VERIFY_IMAGE,
             "command": ["python", "-c", VERIFY_SCRIPT],
             "env": [{"name": "TARGET_TABLE", "value": DEST_TABLE}],
             "resources": {"requests": {"cpu": "100m", "memory": "256Mi"},
                           "limits": {"cpu": "1000m", "memory": "1Gi"}},
         }]}}),
         "--command", "--", "python", "-c", VERIFY_SCRIPT],
        capture_output=True, text=True, timeout=300,
    )
    for line in proc.stdout.splitlines():
        if line.startswith("E2E_RESULT "):
            return json.loads(line[len("E2E_RESULT "):])
    return {"error": f"verify pod produced no result (rc={proc.returncode}): "
                     f"{proc.stdout[-800:]} {proc.stderr[-800:]}"}


def wait_for_rows(expected: int, timeout_s: int, token: str, conn_id: str,
                  expected_us: int | None = None) -> dict:
    deadline = time.time() + timeout_s
    state: dict = {}
    while time.time() < deadline:
        # /initial-load/status only tracks retry-initial-load; the checkpoint
        # view below reflects the tasks enqueued by activate.
        try:
            il = http("GET", f"/api/v1/connections/{conn_id}/initial-load", token=token)
            tables = [
                {k: t.get(k) for k in ("source_table", "chunk_seq", "status",
                                       "rows_written", "error")}
                for t in (il.get("tables") or [])
            ]
            log(f"initial-load: completed={il.get('initial_load_completed')} "
                f"rows={il.get('total_rows_written')} checkpoints={json.dumps(tables)[:600]}")
        except ApiError as exc:
            log(f"initial-load checkpoints unavailable: {exc}")
        state = iceberg_state()
        log(f"iceberg: {json.dumps(state)[:600]}")
        rows_ok = state.get("rows") == expected
        us_ok = expected_us is None or state.get("us_rows") == expected_us
        if rows_ok and us_ok:
            return state
        time.sleep(20)
    return state


def phase_platform() -> str:
    deadline = time.time() + 300
    while True:
        try:
            health = http("GET", "/health")
            break
        except ApiError as exc:
            if time.time() > deadline:
                raise
            log(f"waiting for control-plane: {exc}")
            time.sleep(5)
    record("platform", health.get("status") == "healthy", f"/health -> {health}")

    tok = http("POST", "/api/v1/auth/login", {"username": "admin", "password": "Admin@123"})
    token = tok.get("access_token") if isinstance(tok, dict) else None
    record("platform", bool(token), "admin login returns an access token")
    if not token:
        raise ApiError(f"login failed: {tok}")
    return token


def find_definition(defs: list, connector_types: tuple[str, ...], category: str) -> dict:
    # Match on the exact type: a substring search over the whole definition
    # picks "Amazon S3" (type s3) for "iceberg" because its default warehouse
    # is s3://iceberg-warehouse/, and s3 destinations cannot take Iceberg loads.
    for d in defs:
        if (str(d.get("connector_type", "")).lower() in connector_types
                and str(d.get("category", "")).lower() == category):
            return d
    raise ApiError(f"no {category} connector definition of type {connector_types}; have: "
                   f"{[(d.get('connector_name'), d.get('connector_type'), d.get('category')) for d in defs]}")


def def_id(d: dict) -> str:
    return d.get("connector_id") or d.get("connector_definition_id") or d.get("id")


def phase_pipeline(token: str) -> str:
    defs = items(http("GET", "/api/v1/connector-definitions?limit=100", token=token))
    record("platform", len(defs) >= 4, f"{len(defs)} connector definitions seeded")
    mysql_def = find_definition(defs, ("mysql",), "source")
    ice_def = find_definition(defs, ("iceberg",), "destination")
    log(f"using definitions {mysql_def.get('connector_name')} / {ice_def.get('connector_name')}")

    src = http("POST", "/api/v1/sources", {
        "source_name": "e2e-mysql",
        "connector_definition_id": def_id(mysql_def),
        "connector_version": mysql_def.get("connector_version") or "1.0.0",
        "host": "mysql-source", "port": 3306, "database_name": "test",
        "username": "fusion_user", "password": "fusion_password",
        "config": {},
    }, token=token)
    source_id = src["source_id"]
    record("pipeline", True, f"created MySQL source {source_id}")

    # No body: an explicit body is treated as an override test and does not
    # persist the result onto the source.
    test = http("POST", f"/api/v1/sources/{source_id}/test-connection", token=token)
    record("pipeline", test.get("status") == "success",
           f"source test-connection -> {json.dumps(test)[:300]}")

    disc = http("POST", f"/api/v1/sources/{source_id}/discover", {}, token=token)
    record("pipeline", "customers" in json.dumps(disc), "schema discovery finds test.customers")

    dst = http("POST", "/api/v1/destinations", {
        "destination_name": "e2e-iceberg",
        "connector_definition_id": def_id(ice_def),
        "connector_version": ice_def.get("connector_version") or "1.0.0",
        "status": "active",
        "config": ICEBERG_CONFIG,
    }, token=token)
    dest_id = dst["destination_id"]
    record("pipeline", True, f"created Iceberg destination {dest_id}")

    try:
        dtest = http("POST", f"/api/v1/destinations/{dest_id}/test-connection", token=token)
        record("pipeline", dtest.get("status") == "success",
               f"destination test-connection -> {json.dumps(dtest)[:300]}")
    except ApiError as exc:
        record("pipeline", False, f"destination test-connection error: {exc}")

    conn = http("POST", "/api/v1/connections", {
        "connection_name": "e2e-mysql-to-iceberg",
        "source_id": source_id,
        "destination_id": dest_id,
        "sync_mode": "cdc",
        "sync_type": "REALTIME",
        "status": "draft",
        "streams": [{
            "stream_name": "customers",
            "source_table_name": "customers",
            "source_schema_name": "test",
            "destination_table_name": DEST_TABLE,
            "destination_schema_name": DEST_NAMESPACE,
            "sync_mode": "cdc",
            "primary_keys": ["id"],
        }],
    }, token=token)
    conn_id = conn["connection_id"]
    record("pipeline", True, f"created connection {conn_id}")

    act = http("POST", f"/api/v1/connections/{conn_id}/activate",
               {"validate_first": False, "skip_initial_sync": False}, token=token)
    record("pipeline", str(act.get("status", "")).lower() == "active",
           f"activate -> {json.dumps(act)[:300]}")
    return conn_id


def seed_mysql() -> int:
    mysql(
        "SET SESSION cte_max_recursion_depth = 100000;\n"
        "INSERT INTO customers (email, full_name, country) "
        "WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq "
        f"WHERE n < {SEED_ROWS}) "
        "SELECT CONCAT('user', n, '@e2e.test'), CONCAT('User ', n), 'IN' FROM seq;\n"
    )
    count = int(mysql("SELECT COUNT(*) FROM customers;").strip())
    log(f"seeded MySQL test.customers with {count} rows")
    return count


def mysql_counts(label: str) -> tuple[int, int]:
    total = int(mysql("SELECT COUNT(*) FROM customers;").strip())
    us = int(mysql("SELECT COUNT(*) FROM customers WHERE country = 'US';").strip())
    log(f"MySQL after {label}: {total} rows, {us} with country=US")
    return total, us


# Inserts and updates/deletes are applied as two verified steps: the
# transform-worker stages insert-only CDC batches for the async Iceberg
# committer but commits updates/deletes directly, so a delete of a row inserted
# moments earlier can run before that insert is committed and match nothing.
def apply_cdc_inserts() -> tuple[int, int]:
    mysql(
        "SET SESSION cte_max_recursion_depth = 100000;\n"
        "INSERT INTO customers (email, full_name, country) "
        "WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq "
        f"WHERE n < {CDC_INSERTS}) "
        "SELECT CONCAT('cdc', n, '@e2e.test'), CONCAT('Cdc ', n), 'IN' FROM seq;\n"
    )
    return mysql_counts(f"{CDC_INSERTS} CDC inserts")


def apply_cdc_updates_deletes() -> tuple[int, int]:
    mysql(
        f"UPDATE customers SET country = 'US' ORDER BY id LIMIT {CDC_UPDATES};\n"
        f"DELETE FROM customers WHERE country = 'IN' ORDER BY id DESC LIMIT {CDC_DELETES};\n"
    )
    return mysql_counts(f"{CDC_UPDATES} CDC updates + {CDC_DELETES} deletes")


def verify_cdc(step: str, expected: tuple[int, int], timeout_s: int,
               token: str, conn_id: str) -> bool:
    total, us = expected
    state = wait_for_rows(total, timeout_s, token, conn_id, expected_us=us)
    ok = state.get("rows") == total and state.get("us_rows") == us
    record("cdc", ok,
           f"{step}: Iceberg has {state.get('rows')} rows / {state.get('us_rows')} US, "
           f"expected {total} / {us}"
           + (f" (error: {state['error']})" if state.get("error") else ""))
    return ok


def write_summary() -> None:
    lines = ["## Fusion CDC end-to-end", "", "| Result | Phase | Check |", "|---|---|---|"]
    for phase, ok, detail in RESULTS:
        lines.append(f"| {'✅' if ok else '❌'} | {phase} | {detail.replace('|', '/')[:300]} |")
    text = "\n".join(lines) + "\n"
    path = os.environ.get("GITHUB_STEP_SUMMARY")
    if path:
        with open(path, "a", encoding="utf-8") as fh:
            fh.write(text)
    print(text)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--initial-timeout", type=int, default=900)
    parser.add_argument("--cdc-timeout", type=int, default=600)
    args = parser.parse_args()

    try:
        expected = seed_mysql()
        token = phase_platform()
        conn_id = phase_pipeline(token)

        state = wait_for_rows(expected, args.initial_timeout, token, conn_id)
        record("initial", state.get("rows") == expected,
               f"Iceberg {state.get('table')} has {state.get('rows')} rows, expected {expected}"
               + (f" (error: {state['error']})" if state.get("error") else ""))
        if state.get("rows") != expected:
            return finish()

        if not verify_cdc("inserts", apply_cdc_inserts(), args.cdc_timeout, token, conn_id):
            return finish()
        verify_cdc("updates + deletes", apply_cdc_updates_deletes(), args.cdc_timeout,
                   token, conn_id)
    except Exception as exc:  # noqa: BLE001 - surface every failure in the summary
        record("harness", False, f"{type(exc).__name__}: {exc}")
    return finish()


def finish() -> int:
    write_summary()
    return 0 if RESULTS and all(ok for _, ok, _ in RESULTS) else 1


if __name__ == "__main__":
    sys.exit(main())
