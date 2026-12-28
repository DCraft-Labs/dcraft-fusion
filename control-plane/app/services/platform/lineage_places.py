"""Names of tables outside of this product, by the naming rules of OpenLineage where they have one
(https://openlineage.io/docs/spec/naming). Two connections meet when these names are the same: a table
that one fills can be the source of the next.
"""
from __future__ import annotations

from typing import Any, Dict, NamedTuple, Optional
from urllib.parse import urlsplit

from app.models.source_destination import Destination, Source
from app.services.platform import connect_settings
from app.services.platform.connect_tables import kind_of
from app.services.platform.upkeep_destinations import is_lake

_PORTS = {"postgres": 5432, "mysql": 3306, "mongodb": 27017, "mssql": 1433, "oracle": 1521, "clickhouse": 9000}
_SCHEMES = {"postgresql": "postgres", "pgvector": "postgres", "sqlserver": "mssql", "mongo": "mongodb", "mariadb": "mysql"}


class Dataset(NamedTuple):
    namespace: str
    name: str

    @property
    def key(self) -> str:
        return f"{self.namespace}\n{self.name}".lower()


def _bare(address: Any) -> str:
    """An address without user, password and query."""
    text = str(address or "").strip()
    if "://" not in text:
        return text.split("@")[-1].split("?")[0].rstrip("/")
    parts = urlsplit(text)
    return f"{parts.scheme}://{parts.netloc.split('@')[-1]}{parts.path}".rstrip("/")


def _joined(*parts: Any) -> str:
    return ".".join(str(p) for p in parts if p not in (None, ""))


def _named(kind: str, c: Dict[str, Any], schema: str, table: str, fallback: str) -> Dataset:
    scheme = _SCHEMES.get(kind, kind)
    if scheme in _PORTS:
        host = _bare(c.get("host")).lower() or "unknown"
        server = f"{scheme}://{host}" if ":" in host or "," in host else f"{scheme}://{host}:{c.get('port') or _PORTS[scheme]}"
        if scheme in ("mongodb", "mysql"):
            return Dataset(server, _joined(schema or c.get("database"), table))
        return Dataset(server, _joined(c.get("database") or c.get("service_name"), schema, table))
    if kind == "kafka":
        return Dataset("kafka://" + str(c.get("brokers") or "").split(",")[0].strip(), table)
    if kind == "mqtt":
        return Dataset(f"mqtt://{_bare(c.get('host')).lower()}:{c.get('port') or (1883 if c.get('tls') is False else 8883)}", table)
    if kind == "files_sftp":
        path = "/".join(str(p).strip("/") for p in (c.get("folder"), schema, table) if p)
        return Dataset(f"sftp://{_bare(c.get('host')).lower()}:{c.get('port') or 22}", path)
    if kind == "kinesis":
        return Dataset(f"kinesis://{c.get('region')}", table)
    if kind == "snowflake":
        return Dataset(f"snowflake://{_bare(c.get('account'))}", _joined(c.get("database"), schema, table))
    if kind == "bigquery":
        return Dataset("bigquery", _joined(c.get("project"), schema, table))
    if kind == "redshift":  # OpenLineage: redshift://{cluster}.{region}:{port}
        parts = _bare(c.get("host")).lower().split(".")
        server = f"{parts[0]}.{parts[2]}" if len(parts) > 4 else ".".join(parts)
        return Dataset(f"redshift://{server}:{c.get('port') or 5439}", _joined(c.get("database"), schema, table))
    if kind == "motherduck":
        return Dataset(f"motherduck://{c.get('region')}", _joined(c.get("database"), schema, table))
    if kind == "fabric":
        item = str(c.get("lakehouse") or "")
        item = item if item.endswith(".Lakehouse") or item.count("-") == 4 else f"{item}.Lakehouse"
        return Dataset(f"abfss://{c.get('workspace')}@onelake.dfs.fabric.microsoft.com", f"{item}/Tables/{schema}/{table}")
    if kind in ("files_s3", "files_gcs", "files_azure", "delta"):
        return Dataset(_bucket(kind, c), "/".join(str(p).strip("/") for p in (c.get("folder"), schema, table) if p))
    if kind in ("qdrant", "opensearch", "elasticsearch"):
        return Dataset(_bare(c.get("url")), _joined(schema, table))
    if kind == "pinecone":
        return Dataset(f"pinecone://{c.get('index')}", _joined(schema, table))
    return Dataset(fallback, _joined(schema, table))


def _bucket(kind: str, c: Dict[str, Any]) -> str:
    where = str(c.get("storage") or "")
    if kind == "files_gcs" or where.startswith("Google"):
        return f"gs://{c.get('bucket')}"
    if kind == "files_azure" or c.get("account"):
        return f"abfss://{c.get('container') or c.get('bucket')}@{c.get('account')}.dfs.core.windows.net"
    return f"s3://{c.get('bucket')}"


def source_kind(source: Source) -> str:
    return (source.connector_definition.connector_type or "").lower() if source.connector_definition else ""


def of_source(source: Source, schema: Optional[str], table: str) -> Dataset:
    c = connect_settings.of(source.config) or {"host": source.host, "port": source.port, "database": source.database_name}
    return _named(source_kind(source), c, schema or "", table, f"{source_kind(source) or 'source'}://{source.source_id}")


def of_destination(dest: Destination, schema: str, table: str) -> Dataset:
    raw = dest.connection_config or {}
    if is_lake(dest):  # OpenLineage has no rule for Iceberg; the address of the catalog tells two of them apart
        catalog = _bare(raw.get("catalog_uri") or raw.get("uri") or raw.get("warehouse")) or str(dest.destination_id)
        return Dataset(f"iceberg:{catalog}", _joined(schema, table))
    c = connect_settings.of(raw) or {**raw, "database": raw.get("database_name") or raw.get("database") or raw.get("dbname")}
    return _named(kind_of(dest), c, schema, table, f"{kind_of(dest)}://{dest.destination_id}")
