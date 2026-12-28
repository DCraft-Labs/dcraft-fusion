"""Reads the foreign keys of a source, and in the copy the values that point at nothing."""
from __future__ import annotations

from typing import Any, Dict, List, Sequence, Tuple

from app.models.source_destination import Source
from app.services.platform import sample_rows
from app.services.table_watch import copies
from app.services.table_watch.links import MOST_WAITING, Link
from app.utils import db_tls
from app.utils.db_tester import pg_address

MOST_ROWS = 5_000_000  # of each of the two tables of a lake; more than this is not held in memory here

_PG = """SELECT cn.nspname, c.relname, array_agg(a.attname ORDER BY k.n), pn.nspname, p.relname, array_agg(b.attname ORDER BY k.n)
FROM pg_catalog.pg_constraint f JOIN pg_catalog.pg_class c ON c.oid = f.conrelid JOIN pg_catalog.pg_namespace cn ON cn.oid = c.relnamespace
JOIN pg_catalog.pg_class p ON p.oid = f.confrelid JOIN pg_catalog.pg_namespace pn ON pn.oid = p.relnamespace
CROSS JOIN LATERAL unnest(f.conkey, f.confkey) WITH ORDINALITY AS k(child, parent, n)
JOIN pg_catalog.pg_attribute a ON a.attrelid = f.conrelid AND a.attnum = k.child
JOIN pg_catalog.pg_attribute b ON b.attrelid = f.confrelid AND b.attnum = k.parent
WHERE f.contype = 'f' AND cn.nspname = %s AND c.relname = %s GROUP BY f.oid, cn.nspname, c.relname, pn.nspname, p.relname"""
_MY = """SELECT COLUMN_NAME, REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME, CONSTRAINT_NAME
FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s AND REFERENCED_TABLE_NAME IS NOT NULL
ORDER BY CONSTRAINT_NAME, ORDINAL_POSITION"""


def foreign_keys(source: Source, schema: str, table: str) -> List[Link]:
    """What the source itself declares. Other kinds of source declare nothing that can be read here."""
    kind = (source.connector_definition.connector_type or "").lower()
    if kind in ("postgres", "postgresql"):
        import psycopg2

        with sample_rows._login(source) as (host, port, password), db_tls.postgres(source.ssl_enabled, source.ssl_config) as tls:
            conn = psycopg2.connect(**pg_address(source.host, host, port), dbname=source.database_name, user=source.username, password=password,
                                    connect_timeout=10, application_name="dcraft-table-watch", **tls)
            try:
                with conn.cursor() as cur:
                    cur.execute(_PG, (schema or "public", table))
                    return [Link(f"{s}.{t}", list(c), f"{ps}.{p}", list(pc)) for s, t, c, ps, p, pc in cur.fetchall()]
            finally:
                conn.close()
    if kind in ("mysql", "mariadb"):
        with sample_rows._login(source) as (host, port, password):
            conn = db_tls.mysql_connect(source.ssl_enabled, source.ssl_config, host=host, port=port, user=source.username, password=password,
                                        connect_timeout=10, read_timeout=15, charset="utf8mb4", autocommit=True)
            try:
                with conn.cursor() as cur:
                    cur.execute(_MY, (schema or source.database_name, table))
                    found: Dict[str, Link] = {}
                    for column, parent_schema, parent, parent_column, name in cur.fetchall():
                        link = found.setdefault(name, Link(f"{schema or source.database_name}.{table}", [], f"{parent_schema}.{parent}", []))
                        link.child_columns.append(column)
                        link.parent_columns.append(parent_column)
                    return list(found.values())
            finally:
                conn.close()
    return []


def missing(copy: copies.Copy, child: str, child_columns: Sequence[str], parent: str,
            parent_columns: Sequence[str]) -> Tuple[int, Dict[Tuple[Any, ...], int]]:
    """``(rows of the child that were looked at, {value: rows that point at no row of the parent})``. A row with an
    empty value in one of the columns points at nothing on purpose."""
    if isinstance(copy, copies.Lake):
        return _lake(copy, child, child_columns, parent, parent_columns)
    return _postgres(copy, child, child_columns, parent, parent_columns)


def _read(lake: copies.Lake, ref: str, columns: Sequence[str]) -> Any:
    table = lake._table(ref)
    names = [lake._field(table, column).name for column in columns]
    snapshot = table.current_snapshot()
    total = int((snapshot.summary.additional_properties if snapshot and snapshot.summary else {}).get("total-records") or 0)
    if total > MOST_ROWS:
        raise copies.CannotRead(f"{ref} has more than {MOST_ROWS:,} rows. Links of tables of this size are not checked here yet.")
    return table.scan(selected_fields=tuple(names)).to_arrow().select(names).rename_columns(list(columns))


def _lake(lake: copies.Lake, child: str, child_columns: Sequence[str], parent: str, parent_columns: Sequence[str]) -> Tuple[int, Dict]:
    import pyarrow as pa

    rows = _read(lake, child, child_columns).drop_null()
    targets = _read(lake, parent, parent_columns).drop_null()
    try:  # an int of one table may point at a long of the other
        rows = rows.cast(pa.schema([(c, targets.schema.field(p).type) for c, p in zip(child_columns, parent_columns)]))
    except (pa.ArrowInvalid, pa.ArrowNotImplementedError) as exc:
        raise copies.CannotRead("The columns of the two tables are of types that cannot be compared.") from exc
    alone = rows.join(targets, keys=list(child_columns), right_keys=list(parent_columns), join_type="left anti")
    counted = alone.group_by(list(child_columns)).aggregate([([], "count_all")]).slice(0, MOST_WAITING + 1).to_pylist()
    return rows.num_rows, {tuple(one[c] for c in child_columns): one["count_all"] for one in counted}


def _postgres(copy: Any, child: str, child_columns: Sequence[str], parent: str, parent_columns: Sequence[str]) -> Tuple[int, Dict]:
    from psycopg2 import errors, sql

    schema, table, _, estimate = copy._find(child)
    parent_schema, parent_table, _, _ = copy._find(parent)
    columns = sql.SQL(", ").join(sql.SQL("c.{}").format(sql.Identifier(c)) for c in child_columns)
    filled = sql.SQL(" AND ").join(sql.SQL("c.{} IS NOT NULL").format(sql.Identifier(c)) for c in child_columns)
    same = sql.SQL(" AND ").join(sql.SQL("p.{} = c.{}").format(sql.Identifier(p), sql.Identifier(c))
                                 for c, p in zip(child_columns, parent_columns))
    try:
        copy.cur.execute(sql.SQL("SELECT {cols}, count(*) FROM {child} c WHERE {filled} AND NOT EXISTS (SELECT 1 FROM {parent} p WHERE {same}) "
                                 "GROUP BY {cols} LIMIT %s").format(cols=columns, child=sql.Identifier(schema, table), filled=filled,
                                                                    parent=sql.Identifier(parent_schema, parent_table), same=same), (MOST_WAITING + 1,))
    except errors.QueryCanceled as exc:
        raise copies.CannotRead("The two tables could not be compared in time. Add an index on the key columns at the destination.") from exc
    except (errors.UndefinedColumn, errors.UndefinedFunction) as exc:
        raise copies.CannotRead("The copy has not got these columns, or they are of types that cannot be compared.") from exc
    return max(0, int(estimate)), {tuple(row[:-1]): row[-1] for row in copy.cur.fetchall()}
