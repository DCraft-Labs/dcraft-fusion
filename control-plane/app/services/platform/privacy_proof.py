"""Queues comparisons of a copy with its source and hands ``lakeops`` what it needs to run one."""
from __future__ import annotations

from datetime import datetime, timedelta
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app import connectors
from app.models.connection import Connection, Stream
from app.models.platform import PlatformJob, SuppressedPerson, TableSchema
from app.models.proofs import ProofRun
from app.models.source_destination import Destination, Source
from app.services.platform import capture_columns, capture_modes, connect_settings, jobs, privacy_copies, privacy_events
from app.services.platform.privacy import now, owned
from app.services.platform.privacy_tables import LAKE, POSTGRES, Feed, LakeTable, is_lake, stream_target, survey
from app.utils.crypto import decrypt_secret

KIND = "proof"
LATE = timedelta(days=2)  # a run that deletes old rows can be this late
CONNECT = "connect"
ENGINES = {"postgresql": "postgres", "postgres": "postgres", "postgres-wal": "postgres",
           "mysql": "mysql", "mysql-binlog": "mysql", "mariadb": "mysql",
           "mongodb": "mongodb", "mongo": "mongodb"}
# Of the connect service. The rest is read through APIs that count every call and give no whole table.
WHOLE_SOURCES = ("sqlserver", "oracle", "kafka", "files_s3", "files_gcs", "files_azure")
VECTORS = ("pgvector", "qdrant", "opensearch", "elasticsearch", "pinecone")
COPIES = (LAKE, POSTGRES, "clickhouse", "snowflake", "bigquery", "redshift", "motherduck", "delta", "fabric", *VECTORS)


class CannotProve(Exception):
    """The table cannot be compared. The text says why."""


class AlreadyRunning(CannotProve):
    pass


def kind_of(dest: Destination) -> str:
    if is_lake(dest):
        return LAKE
    kind = (dest.connector_definition.connector_type if dest.connector_definition else "").lower()
    return POSTGRES if kind == "postgresql" else kind


def source_kind(source: Source) -> str:
    return (source.connector_definition.connector_type if source.connector_definition else "").lower()


def _feed(table: Optional[LakeTable], connection_id: Optional[UUID]) -> Feed:
    """The only stream that fills the copy."""
    if connection_id is None:  # the lake copy
        found = table.lake_feeds() if table else []
        if not found:
            raise CannotProve("No connection copies this table into the lake")
    else:
        mine = next((f for f in table.feeds if f.connection_id == connection_id), None) if table else None
        if mine is None:
            raise CannotProve("This connection does not fill this table")
        found = [f for f in table.feeds if f.destination_id == mine.destination_id]
    if len(found) > 1:
        raise CannotProve("Several streams write this table, so it cannot be compared with one source")
    return found[0]


def check(db: Session, bank_id: Optional[UUID], table_ref: str, connection_id: Optional[UUID],
          tables: Optional[Dict[str, LakeTable]] = None) -> Feed:
    """Refuses what can never be compared. The rest shows when both sides are open."""
    feed = _feed((tables if tables is not None else survey(db, bank_id)).get(table_ref), connection_id)
    if feed.outbox:
        raise CannotProve(privacy_events.NOT_COMPARED)
    dest = db.get(Destination, feed.destination_id)
    if (kind := kind_of(dest)) not in COPIES:
        raise CannotProve(f"Tables at destinations of the type '{kind}' cannot be read back, so they cannot be compared")
    conn = db.get(Connection, feed.connection_id)
    _engine(db.get(Source, conn.source_id))
    _follows(db, conn)
    return feed


def _follows(db: Session, connection: Connection) -> None:
    mode = capture_modes.mode_of(db, connection)
    if mode == capture_modes.ONCE:
        raise CannotProve("This table is copied once and does not follow its source, so the two differ as soon as the source changes")
    if mode == capture_modes.CHANGES:
        raise CannotProve("This connection copies only changes, so rows that did not change since are missing on purpose")


def queue(db: Session, bank_id: Optional[UUID], table_ref: str, connection_id: Optional[UUID] = None,
          options: Optional[Dict[str, Any]] = None, schedule_id: Optional[UUID] = None, user_id: Optional[UUID] = None) -> PlatformJob:
    """``options``: ``recent`` {time_column, hours}, ``repair``, ``other`` (a table that another tool fills). The caller commits."""
    options = {k: v for k, v in (options or {}).items() if v}
    feed = check(db, bank_id, table_ref, connection_id)
    if options.get("other"):
        _other(db, bank_id, options["other"])
    if options.get("repair"):
        from app.services.platform import proof_repair
        try:
            proof_repair.check(db, feed.connection_id, table_ref)
        except CannotProve as exc:
            if schedule_id is None:
                raise
            # Looking does no harm, so a schedule goes on and says why nothing was loaded again.
            options = {**options, "repair": False, "no_repair": str(exc)}
    job = jobs.enqueue(db, module="privacy", kind=KIND, bank_id=bank_id, table_ref=table_ref,
                       connection_id=feed.connection_id, destination_id=feed.destination_id, exclusive=False,
                       max_attempts=2, payload=options, dedupe_key=f"{KIND}:{feed.destination_id}:{table_ref}")
    if job is None:
        raise AlreadyRunning("A comparison of this table is already waiting or running")
    db.add(ProofRun(bank_id=bank_id, proof_schedule_id=schedule_id, job_id=job.job_id, connection_id=feed.connection_id,
                    destination_id=feed.destination_id, table_ref=table_ref, options=options, started_by=user_id, started_at=now()))
    db.flush()
    return job


def _engine(source: Source) -> str:
    kind = source_kind(source)
    if kind in ENGINES:
        return ENGINES[kind]
    found = connectors.find("source", kind)
    if kind in WHOLE_SOURCES and connect_settings.of(source.config) is not None:
        return CONNECT
    if found is not None and kind not in WHOLE_SOURCES:
        raise CannotProve(f"{found.name} cannot be compared: it is read through an API that limits the calls and gives no whole table to compare with")
    raise CannotProve(f"Sources of type '{kind}' cannot be compared")


def _source(source: Source) -> Dict[str, Any]:
    engine = _engine(source)
    if engine == CONNECT:
        return {"engine": CONNECT, "kind": source_kind(source), "settings": connect_settings.unseal(connect_settings.of(source.config))}
    return {
        "engine": engine, "host": source.host, "port": source.port,
        "database": source.database_name, "username": source.username,
        "password": decrypt_secret(source.password_encrypted) if source.password_encrypted else "",
        "ssl_enabled": source.ssl_enabled, "ssl_config": source.ssl_config or {},
        "ssh_tunnel": bool((source.ssh_config or {}).get("tunnel_host")), "config": source.config or {},
    }


def stream_of(db: Session, job: PlatformJob) -> Tuple[Connection, Stream, Destination]:
    """The stream that fills the table of a job."""
    rows = (owned(db.query(Stream, Connection, Destination), Connection, job.bank_id)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Connection.connection_id == job.connection_id, Connection.is_deleted.is_(False), Stream.is_enabled.is_(True)))
    for stream, conn, dest in rows:
        if stream_target(stream, dest) == job.table_ref:
            return conn, stream, dest
    raise CannotProve("The connection no longer writes this table")


def newest_schema(db: Session, connection_id: UUID, stream: Stream) -> Optional[TableSchema]:
    return (db.query(TableSchema).filter(
        TableSchema.connection_id == connection_id, TableSchema.source_table == stream.source_table_name,
        TableSchema.source_schema == (stream.source_schema_name or "")).order_by(TableSchema.schema_id.desc()).first())


def _copy(db: Session, job: PlatformJob, dest: Destination) -> Optional[Dict[str, Any]]:
    """Where the copy is. None: in the lake, whose tables a worker finds by the job."""
    if is_lake(dest):
        return None
    try:
        found = privacy_copies.place(db, job)
    except privacy_copies.NoPlace as exc:
        raise CannotProve(str(exc))
    return {"destination_id": str(dest.destination_id), "name": dest.destination_name, **{k: found[k] for k in ("kind", "settings", "schema", "table")}}


def _other(db: Session, bank_id: Optional[UUID], other: Dict[str, Any]) -> Destination:
    dest = db.get(Destination, UUID(str(other["destination_id"])))
    if dest is None or dest.is_deleted or dest.bank_id != bank_id:
        raise CannotProve("The destination with the table of the other tool was deleted")
    if (kind := kind_of(dest)) not in COPIES or kind in VECTORS:
        raise CannotProve(f"Tables at destinations of the type '{kind}' cannot be compared with the source of another tool")
    return dest


def _other_place(db: Session, bank_id: Optional[UUID], other: Dict[str, Any]) -> Dict[str, Any]:
    dest = _other(db, bank_id, other)
    kind = kind_of(dest)
    if kind == LAKE:
        login: Dict[str, Any] = {}
    elif kind == POSTGRES:
        login = privacy_copies._postgres_settings(dest)
    else:
        login = connect_settings.unseal(connect_settings.of(dest.connection_config))
    return {"kind": kind, "destination_id": str(dest.destination_id), "settings": login, "schema": other["schema"], "table": other["table"],
            "name": other.get("name") or dest.destination_name, "deleted_column": other.get("deleted_column") or "",
            "lag_minutes": other.get("lag_minutes") or 0}


def task(db: Session, job: PlatformJob) -> Dict[str, Any]:
    """Source address and password, columns to skip, people to leave out. Holds secrets: never log it."""
    table = survey(db, job.bank_id).get(job.table_ref)
    feed = next((f for f in table.feeds if f.connection_id == job.connection_id), None) if table else None
    if feed is None:
        raise CannotProve("The connection no longer writes this table")
    if feed.outbox:
        raise CannotProve(privacy_events.NOT_COMPARED)
    conn, stream, dest = stream_of(db, job)
    _follows(db, conn)
    source = db.get(Source, conn.source_id)
    people: List[str] = [p for (p,) in owned(db.query(SuppressedPerson.person_hash), SuppressedPerson, job.bank_id)
                         .filter(SuppressedPerson.table_ref == job.table_ref,
                                 SuppressedPerson.released_at.is_(None)).distinct()]
    chosen = capture_columns.of_table(db, job.connection_id, feed.source_schema, feed.source_table)
    if people and not feed.person_field:
        raise CannotProve("People were erased from this table, but its person key can no longer be read at the source")
    options, address = job.payload or {}, _source(source)
    keys, columns = feed.primary_keys, []
    if address["engine"] == CONNECT:
        schema = newest_schema(db, conn.connection_id, stream)
        if schema is None:
            raise CannotProve("Nothing was read from this table yet, so there is nothing to compare")
        columns, keys = schema.columns or [], schema.primary_keys or keys
    return {
        "source": address,
        "source_schema": feed.source_schema, "source_table": feed.source_table, "primary_keys": keys,
        "steps": feed.steps, "person_field": capture_columns.source_of(chosen, feed.person_field), "suppressed": people,
        "column_choice": capture_columns.for_worker(chosen),
        "retention": _retention(db, job.bank_id, job.table_ref) if is_lake(dest) else None,
        "cursor_field": stream.cursor_field or "", "columns": columns, "copy": _copy(db, job, dest),
        "other": _other_place(db, job.bank_id, options["other"]) if options.get("other") else None,
        "recent": options.get("recent"), "repair": bool(options.get("repair")),
    }


def _retention(db: Session, bank_id: Optional[UUID], table_ref: str) -> Optional[Dict[str, Any]]:
    """Rows that the lake deletes by their age are not missing."""
    try:
        from app.services.platform import upkeep_retention
    except ImportError:  # this version of the upkeep module deletes no rows by age
        return None
    found = upkeep_retention.limits(db, bank_id).get(table_ref)
    if not found:
        return None
    return {"time_column": found["time_column"], "leave_out_before": (datetime.fromisoformat(found["before"]) + LATE).isoformat()}


def outcome(job: PlatformJob) -> Dict[str, Any]:
    result = job.result or {}
    fields = ("source_rows", "lake_rows", "missing", "extra", "different", "safe_pos", "unconfirmed",
              "suppressed_rows", "columns_compared", "columns_skipped", "truncated", "notes",
              "duplicates", "differing_keys")
    return {"job_id": str(job.job_id), "table_ref": job.table_ref, "status": job.status,
            **{f: result.get(f) for f in fields}, "error": job.error,
            "created_at": job.created_at, "finished_at": job.finished_at}
