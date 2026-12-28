"""Reads what the copy of a table holds: its newest time, how many rows, and how empty its columns are.

For a lake only the table's metadata is read, never its data files. For PostgreSQL the database is asked."""
from __future__ import annotations

import logging
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Iterator, List, NamedTuple, Optional, Protocol, Tuple

from app.models.source_destination import Destination
from app.services.platform import connect_tables
from app.services.platform.upkeep_destinations import is_lake
from app.services.table_watch.judge import ROUNDING, Sample
from app.services.table_watch.sources import MONGO_ID, SECONDS, SMALL_BYTES, CannotRead, as_time

log = logging.getLogger(__name__)

MOST_MANIFESTS = 200  # of one table in one look
EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)


class Content(NamedTuple):
    rows: int
    sample: Sample


class Copy(Protocol):
    def newest(self, table: str, column: str, wanted: Optional[datetime]) -> Optional[datetime]: ...
    def content(self, table: str, mark: Optional[str]) -> Content: ...
    def rows(self, table: str, limit: int) -> List[Dict[str, Any]]: ...


@contextmanager
def open_copy(dest: Destination) -> Iterator[Copy]:
    if is_lake(dest):
        from app.utils.iceberg_catalog import load_catalog
        from app.utils.iceberg_tester import uses_installation_keys

        config = dest.connection_config or {}
        yield Lake(load_catalog(config), dest.destination_id if uses_installation_keys(config) else None)
    elif connect_tables.kind_of(dest) in connect_tables.POSTGRES:
        with _postgres(dest.connection_config or {}) as copy:
            yield copy
    else:
        raise CannotRead("The copy can be checked in a lake or in PostgreSQL. For this kind of destination we cannot look into the copy yet.")


# ---------------------------------------------------------------- lake


def _bound(kind: Any, raw: Optional[bytes], column: str) -> Optional[datetime]:
    """The highest value of a column in one file, from the statistics of the file."""
    from pyiceberg.conversions import from_bytes

    if raw is None:
        return None
    value, name = from_bytes(kind, raw), str(kind)
    if name == "string":
        if column == MONGO_ID:  # cut after 16 characters, but the time is in the first 8
            return datetime.fromtimestamp(int(value[:8], 16), timezone.utc)
        return as_time(value)
    if name == "date":
        return EPOCH + timedelta(days=value)
    return EPOCH + timedelta(microseconds=value // 1000 if name.endswith("_ns") else value)


class Lake:
    def __init__(self, catalog: Any, through_lakeops: Any = None):
        """``through_lakeops``: the id of a destination whose files only lakeops has the keys for."""
        self.catalog, self.through_lakeops, self.open = catalog, through_lakeops, {}

    def _table(self, ref: str) -> Any:
        from pyiceberg.exceptions import NoSuchTableError

        if ref not in self.open:
            try:
                table = self.catalog.load_table(tuple(ref.rsplit(".", 1)))
            except NoSuchTableError as exc:
                raise CannotRead("The table does not exist in the lake yet.") from exc
            if self.through_lakeops is not None:
                from app.services.table_watch.lakeops_files import LakeopsFiles

                table.io = LakeopsFiles(self.through_lakeops, ref)
            self.open = {ref: table}  # only the last one is kept
        return self.open[ref]

    @staticmethod
    def _field(table: Any, column: str) -> Any:
        for field in table.schema().fields:
            if field.name.lower() == column.lower():
                return field
        raise CannotRead(f"The copy has no column {column}.")

    @staticmethod
    def _manifests(table: Any) -> List[Any]:
        """Lists of data files, the newest first."""
        from pyiceberg.manifest import ManifestContent

        snapshot = table.current_snapshot()
        found = [m for m in snapshot.manifests(table.io) if m.content == ManifestContent.DATA] if snapshot else []
        return sorted(found, key=lambda m: -(m.sequence_number or 0))

    def newest(self, ref: str, column: str, wanted: Optional[datetime]) -> Optional[datetime]:
        """Stops as soon as a file has the wanted row or a newer one: then the copy is not behind."""
        table = self._table(ref)
        field, best = self._field(table, column), None
        if str(field.field_type) not in ("timestamp", "timestamptz", "timestamp_ns", "timestamptz_ns", "date", "string"):
            raise CannotRead(f"The column {column} is not a time in the copy.")
        manifests, files, silent = self._manifests(table), 0, 0
        for manifest in manifests[:MOST_MANIFESTS]:
            for entry in manifest.fetch_manifest_entry(table.io, discard_deleted=True):
                files += 1
                raw = (entry.data_file.upper_bounds or {}).get(field.field_id)
                silent += raw is None and entry.data_file.record_count > (entry.data_file.null_value_counts or {}).get(field.field_id, 0)
                try:
                    value = _bound(field.field_type, raw, column)
                except ValueError as exc:
                    raise CannotRead(f"The column {column} does not hold times in the copy.") from exc
                if value is not None and (best is None or value > best):
                    best = value
            if wanted is not None and best is not None and best + ROUNDING >= wanted:
                return best
        if len(manifests) > MOST_MANIFESTS:
            raise CannotRead("The table has too many lists of files to look through. Switch on its upkeep.")
        if silent:
            raise CannotRead(f"{silent} of {files} files of the copy do not say what their newest {column} is.")
        return best

    def content(self, ref: str, mark: Optional[str]) -> Content:
        table = self._table(ref)
        snapshot = table.current_snapshot()
        if snapshot is None:
            return Content(0, Sample(0, {}, mark))
        summary = snapshot.summary.additional_properties if snapshot.summary else {}
        if summary.get("total-records") is None:
            raise CannotRead("The lake does not say how many rows the table has.")
        rows = max(0, int(summary["total-records"]) - int(summary.get("total-position-deletes") or 0))
        since, now = int(mark or -1), snapshot.sequence_number or 0
        manifests = [m for m in self._manifests(table) if (m.sequence_number or 0) > since]
        if len(manifests) > MOST_MANIFESTS:  # the first look at a very large table
            manifests = manifests[:MOST_MANIFESTS]
        names = {f.field_id: f.name for f in table.schema().fields if not f.name.startswith("_cdc_")}
        read, empty, counted = 0, dict.fromkeys(names, 0), dict.fromkeys(names, 0)
        for manifest in manifests:
            for entry in manifest.fetch_manifest_entry(table.io, discard_deleted=True):
                if (entry.sequence_number or manifest.sequence_number or 0) <= since:
                    continue
                file = entry.data_file
                read += file.record_count
                for field_id, nulls in (file.null_value_counts or {}).items():
                    if field_id in names:
                        empty[field_id] += nulls
                        counted[field_id] += file.record_count
        shares = {name: 100 * empty[i] / counted[i] for i, name in names.items() if counted[i] and counted[i] >= read / 2}
        return Content(rows, Sample(read, shares, str(now)))


    def rows(self, ref: str, limit: int) -> List[Dict[str, Any]]:
        """Some of the newest rows, for a look at their values. Only the files that were added last are read."""
        from pyiceberg.expressions import AlwaysTrue
        from pyiceberg.io.pyarrow import ArrowScan

        table = self._table(ref)
        newest, seen = set(), 0
        for manifest in self._manifests(table)[:MOST_MANIFESTS]:
            for entry in manifest.fetch_manifest_entry(table.io, discard_deleted=True):
                newest.add(entry.data_file.file_path)
                seen += entry.data_file.record_count
            if seen >= limit:
                break
        tasks = [t for t in table.scan().plan_files() if t.file.file_path in newest] if newest else []
        if not tasks:
            return []
        return ArrowScan(table.metadata, table.io, table.schema(), AlwaysTrue(), limit=limit).to_table(tasks).to_pylist()


# ---------------------------------------------------------------- PostgreSQL


@contextmanager
def _postgres(config: Dict[str, Any]) -> Iterator[Copy]:
    import psycopg2

    from app.utils.crypto import decrypt_secret
    from app.utils import db_tls
    from app.utils.db_tester import direct_address

    password = config.get("password") or (decrypt_secret(config["password_encrypted"]) if config.get("password_encrypted") else "")
    with db_tls.postgres(config.get("ssl_enabled"), config.get("ssl_config")) as tls:
        conn = psycopg2.connect(**direct_address(config.get("host") or "", int(config.get("port") or 5432)), dbname=config.get("database_name") or config.get("database") or config.get("dbname"),
                                user=config.get("username") or config.get("user"), password=password, connect_timeout=10,
                                application_name="dcraft-table-watch", **tls)
        conn.set_session(readonly=True, autocommit=True)
        try:
            with conn.cursor() as cur:
                cur.execute(f"SET statement_timeout = '{SECONDS}s'; SET lock_timeout = '1s'; SET TimeZone = 'UTC'")
                yield Postgres(cur)
        finally:
            conn.close()


class Postgres:
    def __init__(self, cur: Any):
        self.cur = cur

    def _find(self, ref: str) -> Tuple[str, str, int, float]:
        schema, table = ref.rsplit(".", 1)
        self.cur.execute("SELECT n.nspname, c.relname, pg_catalog.pg_table_size(c.oid), c.reltuples FROM pg_catalog.pg_class c "
                         "JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE lower(n.nspname) = lower(%s) AND lower(c.relname) = lower(%s) "
                         "AND c.relkind IN ('r', 'p') ORDER BY (n.nspname, c.relname) = (%s, %s) DESC LIMIT 1", (schema, table, schema, table))
        found = self.cur.fetchone()
        if found is None:
            raise CannotRead("The table does not exist at the destination yet.")
        return found

    def newest(self, ref: str, column: str, _wanted: Optional[datetime]) -> Optional[datetime]:
        from psycopg2 import errors, sql

        schema, table, size, _ = self._find(ref)
        self.cur.execute("SELECT a.attname, a.atttypid IN (1082, 1114, 1184), EXISTS (SELECT 1 FROM pg_catalog.pg_index i WHERE i.indrelid = a.attrelid AND i.indkey[0] = a.attnum "
                         "AND i.indisvalid AND i.indpred IS NULL) FROM pg_catalog.pg_attribute a WHERE a.attrelid = %s::regclass AND a.attnum > 0 "
                         "AND NOT a.attisdropped AND lower(a.attname) = lower(%s)", (sql.Identifier(schema, table).as_string(self.cur), column))
        found = self.cur.fetchone()
        if found is None:
            raise CannotRead(f"The copy has no column {column}.")
        name, is_time, indexed = found
        if not indexed and size > SMALL_BYTES:
            raise CannotRead(f"The column {name} of the copy has no index, and asking for its newest value would read the whole table. Add one at the destination.")
        try:
            self.cur.execute(sql.SQL("SELECT max({})::text FROM {}").format(sql.Identifier(name), sql.Identifier(schema, table)))
        except errors.QueryCanceled as exc:
            raise CannotRead(f"The newest value of {name} was not found within {SECONDS} seconds. Add an index on it at the destination.") from exc
        value = self.cur.fetchone()[0]
        if value and column == MONGO_ID and not is_time:
            return datetime.fromtimestamp(int(value[:8], 16), timezone.utc)
        try:
            return as_time(value + ":00" if value and value[-3:-2] in "+-" and ":" in value else value)
        except ValueError as exc:
            raise CannotRead(f"The column {name} does not hold times in the copy.") from exc

    def content(self, ref: str, _mark: Optional[str]) -> Content:
        from psycopg2 import errors, sql

        schema, table, size, estimate = self._find(ref)
        rows = int(estimate)
        if size < SMALL_BYTES or rows < 0:
            try:
                self.cur.execute(sql.SQL("SELECT count(*) FROM {}").format(sql.Identifier(schema, table)))
                rows = self.cur.fetchone()[0]
            except errors.QueryCanceled as exc:
                raise CannotRead("The rows could not be counted in time, and PostgreSQL has no estimate. Run ANALYZE on the table.") from exc
        self.cur.execute("SELECT attname, null_frac FROM pg_catalog.pg_stats WHERE schemaname = %s AND tablename = %s", (schema, table))
        return Content(rows, Sample(rows, {name: 100 * share for name, share in self.cur.fetchall()}))

    def rows(self, ref: str, limit: int) -> List[Dict[str, Any]]:
        from psycopg2 import errors, sql

        schema, table, _, estimate = self._find(ref)
        # A large table is sampled in places all over it, not only at its beginning.
        where = sql.SQL(" TABLESAMPLE SYSTEM ({})").format(sql.Literal(round(200 * limit / estimate, 6))) if estimate > 10 * limit else sql.SQL("")
        try:
            self.cur.execute(sql.SQL("SELECT * FROM {}{} LIMIT %s").format(sql.Identifier(schema, table), where), (limit,))
        except errors.QueryCanceled as exc:
            raise CannotRead(f"No rows of the copy could be read within {SECONDS} seconds.") from exc
        names = [c.name for c in self.cur.description]
        return [dict(zip(names, row)) for row in self.cur.fetchall()]
