"""Standing IcebergCommitter entrypoint for local docker-compose.

In production (K8s) each connection gets its own committer sidecar,
provisioned dynamically by control-plane. This dev compose stack has no
such provisioner, so this wrapper polls the metadata DB directly for the
active CDC-mode connection(s) targeting an Iceberg destination and starts
IcebergCommitter for each one it finds -- no manual --connection-id, no
docker exec, survives container restarts on its own (restart: unless-stopped
+ re-discovery on every boot).
"""
from __future__ import annotations

import base64
import hashlib
import json
import logging
import os
import time

log = logging.getLogger(__name__)

METADATA_DB_DSN = os.environ.get("METADATA_DB_DSN", "")
REDIS_URL = os.environ.get("REDIS_URL", "")
POLL_INTERVAL_S = float(os.environ.get("COMMITTER_DISCOVERY_POLL_S", "10"))


def _dsn_to_psycopg_kwargs(dsn: str) -> dict:
    parts = dict(p.split("=", 1) for p in dsn.split() if "=" in p)
    return {
        "host": parts.get("host", "localhost"),
        "port": int(parts.get("port", 5432)),
        "dbname": parts.get("dbname", "postgres"),
        "user": parts.get("user", "postgres"),
        "password": parts.get("password", ""),
    }


def _opened(value):
    """Settings as the control plane reads them (app/utils/stored_secrets.py): secrets are encrypted one by one."""
    if isinstance(value, dict):
        return {k: v if k in ("connect", "password_encrypted") else _opened(v) for k, v in value.items()}
    if isinstance(value, list):
        return [_opened(v) for v in value]
    if isinstance(value, str) and value.startswith("secret:gAAAA"):
        from cryptography.fernet import Fernet

        if not os.environ.get("ENCRYPTION_KEY"):
            raise RuntimeError("ENCRYPTION_KEY is not set, so the keys of the storage cannot be read")
        key = base64.urlsafe_b64encode(hashlib.sha256(os.environ["ENCRYPTION_KEY"].encode()).digest())
        return json.loads(Fernet(key).decrypt(value[len("secret:"):].encode()))
    return value


def discover_iceberg_cdc_connections():
    """Return [{connection_id, tables, catalog_config, namespace}, ...] for
    every active connection whose destination type is iceberg and whose
    sync_mode is cdc. Best-effort: returns [] on any DB error."""
    import psycopg2
    import psycopg2.extras

    kwargs = _dsn_to_psycopg_kwargs(METADATA_DB_DSN)
    out = []
    try:
        conn = psycopg2.connect(**kwargs)
        conn.autocommit = True
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute("""
            SELECT c.connection_id AS connection_id, c.destination_id, d.connection_config,
                   cd.connector_type AS dest_type
            FROM connections c
            JOIN destinations d ON d.destination_id = c.destination_id
            JOIN connector_definitions cd ON cd.connector_id = d.connector_definition_id
            WHERE c.sync_mode = 'cdc' AND cd.connector_type = 'iceberg'
              AND c.status = 'active'
              AND (c.is_deleted IS NOT TRUE)
              AND (d.is_deleted IS NOT TRUE)
        """)
        rows = cur.fetchall()
        for row in rows:
            cur2 = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
            cur2.execute("""
                SELECT destination_table_name FROM streams
                WHERE connection_id = %s AND is_enabled IS NOT FALSE
            """, (row["connection_id"],))
            tables = [r["destination_table_name"] for r in cur2.fetchall()]
            if not tables:
                continue
            dest_cfg = row["connection_config"]
            if isinstance(dest_cfg, str):
                dest_cfg = json.loads(dest_cfg)
            dest_cfg = _opened(dest_cfg)
            out.append({
                "connection_id": str(row["connection_id"]),
                "tables": tables,
                "catalog_config": dest_cfg,
                "namespace": dest_cfg.get("namespace", "fusion"),
            })
        conn.close()
    except Exception as e:
        log.warning("committer-autodiscover: DB discovery failed (%s) - will retry", e)
    return out


def main():
    missing = [name for name, value in (("METADATA_DB_DSN", METADATA_DB_DSN), ("REDIS_URL", REDIS_URL)) if not value]
    if missing:
        raise SystemExit(f"{' and '.join(missing)} must be set. There is no default, because it would hold a password")
    logging.basicConfig(
        level=os.environ.get("LOG_LEVEL", "INFO"),
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
    )
    import redis as redis_lib
    from iceberg_writer import load_catalog
    from iceberg_committer import IcebergCommitter

    started_connections = {}  # connection_id -> IcebergCommitter
    dest_configs = {}  # connection_id -> catalog_config (needed for run_maintenance_cycle)
    cycle_counts = {}  # connection_id -> cycles since last maintenance

    # Disk-safety: without periodic maintenance, every micro-commit (this
    # session saw single-event commits under CDC load) leaves its own small
    # Parquet file + manifest + snapshot forever -- nothing ever compacts
    # small files or expires old snapshots. Left disabled (the module
    # default), this was a real contributor to the Docker VM disk filling
    # up under sustained load. Every N drain cycles, run the full
    # expire/compact/sweep lifecycle for each known committer.
    maintenance_every_n_cycles = int(os.environ.get("COMMITTER_MAINTENANCE_EVERY_N_CYCLES", "20"))

    while True:
        found = discover_iceberg_cdc_connections()
        for entry in found:
            cid = entry["connection_id"]
            if cid in started_connections:
                continue
            try:
                rc = redis_lib.from_url(REDIS_URL)
                catalog = load_catalog(entry["catalog_config"])
                committer = IcebergCommitter(
                    catalog, rc, cid, entry["tables"], namespace=entry["namespace"],
                )
                log.info("committer-autodiscover: starting committer for connection=%s tables=%s "
                          "(maintenance every %d cycles)",
                          cid, entry["tables"], maintenance_every_n_cycles)
                committer.orphan_sweep_all(register=True)
                started_connections[cid] = committer
                dest_configs[cid] = entry["catalog_config"]
                cycle_counts[cid] = 0
            except Exception as e:
                log.exception("committer-autodiscover: failed to start committer for connection=%s (%s)",
                              cid, e)

        if not started_connections:
            time.sleep(POLL_INTERVAL_S)
            continue

        # Run one drain cycle per known committer, then re-poll for new connections.
        for cid, committer in list(started_connections.items()):
            try:
                committer.run_cycle()
                cycle_counts[cid] += 1
                if maintenance_every_n_cycles > 0 and cycle_counts[cid] >= maintenance_every_n_cycles:
                    cycle_counts[cid] = 0
                    log.info("committer-autodiscover: running maintenance cycle for connection=%s", cid)
                    committer.run_maintenance_cycle(dest_config=dest_configs[cid])
            except Exception as e:
                log.exception("committer-autodiscover: run_cycle failed for connection=%s (%s)", cid, e)
        time.sleep(1.0)


if __name__ == "__main__":
    main()
