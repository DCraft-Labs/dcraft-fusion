"""Copies of a table outside the lake: which destinations can erase a person, and where a table is there.

The jobs run in the ``connect`` service (``platform-go/internal/copies``), next to the writer.
"""
from __future__ import annotations

import json
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.platform import PlatformJob, TableSchema
from app.models.source_destination import Destination
from app.services.platform import connect_settings, privacy_known
from app.services.platform.privacy import owned
from app.services.platform.privacy_tables import (
    LAKE, POSTGRES, engine_of, keys_of, steps_of, stream_target, target_schema)
from app.utils.crypto import decrypt_secret

ERASE_COPY, VERIFY_COPY = "erase_copy", "verify_copy"

# What a destination keeps after a person was erased from it. Shown in the certificate.
REMAINS = {
    POSTGRES: ["Dead rows in the table's files until PostgreSQL has cleaned them up, its write-ahead log, and its replicas and backups."],
    "clickhouse": ["Old files that ClickHouse deletes some minutes after the erasure, its backups, and its log of queries.",
                   "The key of the removed row, which stays as a delete mark. Where the key is itself personal, the row is removed without a mark."],
    "snowflake": ["Time Travel for the days set at the destination, then 7 days of Fail-safe unless the table is transient. Only Snowflake can read Fail-safe."],
    "bigquery": ["Up to 2 days in the write buffer, then the days of time travel, then 7 days of fail-safe that only Google can read."],
    "redshift": ["Redshift's disks until its next VACUUM DELETE, and its snapshots until they are deleted.",
                 "Old versions of batch files, if the S3 bucket for batches keeps versions."],
    "motherduck": ["The history of the database for the days set in MotherDuck, then up to 7 days of fail-safe that only MotherDuck can read.",
                   "Old versions of batch files, if the S3 bucket for batches keeps versions."],
    "delta": ["Old files for the days set at the destination and up to one day more. They are deleted only while the destination is in use."],
    "fabric": ["Old files for the days set at the destination and up to one day more. They are deleted only while the destination is in use.",
               "Deleted files, which OneLake keeps for 7 more days unless the workspace has another setting."],
    "pgvector": ["Dead rows in the table's files until PostgreSQL has cleaned them up, its write-ahead log, and its replicas and backups."],
    "qdrant": ["Points marked as deleted, in Qdrant's files, until it rewrites the segment. Its snapshots."],
    "opensearch": ["Deleted documents in OpenSearch's files until it has merged them. Its snapshots."],
    "elasticsearch": ["Deleted documents in Elasticsearch's files until it has merged them. Its snapshots."],
    "pinecone": ["Deleted data that Pinecone says it can retain for up to 90 days, and its backups."],
}


class NoPlace(Exception):
    """The table is not in this destination any more. The text is safe to show."""


def remains(engine: str) -> List[str]:
    return REMAINS.get(engine, [])


def _postgres_settings(dest: Destination) -> Dict[str, Any]:
    raw = dest.connection_config or {}
    config = dict(json.loads(raw) if isinstance(raw, str) else raw)
    encrypted = config.pop("password_encrypted", None)
    if encrypted and not config.get("password"):
        config["password"] = decrypt_secret(encrypted)
    return config


def columns_of(db: Session, connection_id: UUID, source_schema: Optional[str], source_table: str) -> List[Dict[str, Any]]:
    """All columns the table ever had in this connection, the newest type first. Stored columns never go away."""
    out: Dict[str, Dict[str, Any]] = {}
    for (columns,) in (db.query(TableSchema.columns)
                       .filter(TableSchema.connection_id == connection_id,
                               TableSchema.source_schema == (source_schema or ""),
                               TableSchema.source_table == source_table)
                       .order_by(TableSchema.schema_id.desc())):
        for column in columns or []:
            out.setdefault(column["name"], column)
    return list(out.values())


def place(db: Session, job: PlatformJob) -> Dict[str, Any]:
    """Where the table of a job is, with the login. Only for the worker that runs the job."""
    dest: Optional[Destination] = db.get(Destination, job.destination_id) if job.destination_id else None
    if dest is None or dest.is_deleted or dest.bank_id != job.bank_id:
        raise NoPlace("The destination was deleted")
    engine = engine_of(dest)
    if engine in (None, LAKE):
        raise NoPlace("This destination is not one that the connect service erases from")
    streams = [(s, c) for s, c in owned(db.query(Stream, Connection), Connection, job.bank_id)
               .join(Connection, Connection.connection_id == Stream.connection_id)
               .filter(Connection.destination_id == dest.destination_id, Connection.is_deleted.is_(False))
               .order_by(Stream.is_enabled.desc(), Connection.created_at)
               if stream_target(s, dest) == job.table_ref]
    if streams:
        # Two connections may write one table. The first with a column list describes it.
        stream, columns = streams[0][0], []
        for candidate, conn in streams:
            columns = columns_of(db, conn.connection_id, candidate.source_schema_name, candidate.source_table_name)
            if columns:
                stream = candidate
                break
        facts = {"schema": target_schema(stream, dest), "table": stream.destination_table_name or stream.source_table_name,
                 "keys": keys_of(stream.primary_keys) or ["id"], "steps": steps_of(stream)}
        connections = sorted({str(c.connection_id) for _, c in streams})
    else:
        old = privacy_known.of(db, job.bank_id, dest.destination_id, job.table_ref)
        if old is None:
            raise NoPlace("No connection writes this table any more, so its name and columns in the destination are not known")
        facts, connections = old.facts, [str(old.connection_id)]
        columns = columns_of(db, old.connection_id, facts["source_schema"], facts["source_table"])
    from app.services.platform import privacy_sealed  # it needs this file
    if engine == POSTGRES:
        settings = _postgres_settings(dest)
    else:
        settings = connect_settings.unseal(connect_settings.of(dest.connection_config))
    return {"kind": engine, "settings": settings, "schema": facts["schema"], "table": facts["table"], "keys": facts["keys"],
            "columns": columns, "steps": facts["steps"], "connections": connections,
            "sealed": privacy_sealed.plan_for(db, job.bank_id, job.table_ref)}
