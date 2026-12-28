"""What each Iceberg catalog allows, and how the Go lake writers sign in to it.

Checked against the makers' documentation in December 2026. Nessie and SQL are the only ones tested
here against real servers; see ``max_format`` and ``refuses`` for what we never try.
"""
from __future__ import annotations

import json
import re
from dataclasses import dataclass, field
from typing import Any, Dict, Optional
from urllib.parse import parse_qsl, urlparse

from app.config import settings
from app.utils import addresses

GOOGLE_TOKEN_URI = "https://oauth2.googleapis.com/token"
BIGLAKE_URI = "https://biglake.googleapis.com/iceberg/v1/restcatalog"


# Google's own addresses for BigLake: the global one, with client certificates, and those of single regions.
_BIGLAKE_HOST = re.compile(r"biglake([.-][a-z0-9.-]+)?\.googleapis\.com")
NO_IDENTITY = ("The destination has no keys, so it would sign in as this installation itself. The operator has not "
               "switched that on (LAKE_OWN_IDENTITY). Enter keys in the destination")


class Unsupported(Exception):
    """The destination cannot be opened by the Go lake writers."""


def address(what: str, url: Any) -> str:
    """An http(s) address that a person typed. The lake writers check again when they connect."""
    try:
        return addresses.check_url(url)
    except addresses.BlockedAddress as exc:
        raise Unsupported(f"{what}: {exc}") from None


@dataclass(frozen=True)
class Catalog:
    label: str
    max_format: int = 3
    default_format: int = 2
    # Upkeep jobs we must not run, with the reason people are shown.
    refuses: Dict[str, str] = field(default_factory=dict)
    # Storage access never comes from the lake writers' own environment.
    own_storage: bool = False
    # Whether one commit can change several tables: "yes", "no", or "server": the server says so, and the lake writer asks it.
    one_step: str = "no"


_NESSIE_FILES = "On Nessie, removing old versions also removes unused files, so there is no job of its own for it"
_S3T = "Amazon S3 Tables does this by itself. Change its schedule in the table bucket's maintenance settings"
_UNITY = "Unity Catalog does this by itself (predictive optimization) and does not let other programs do it"
_HISTORY = "{} removes old versions of its tables by itself, also the one a history has to begin with"
_CLASSES = "{} decides by itself where it keeps the files of its tables"
_COLD = ("cold", "cold_preview")
_BY_ITSELF = ("compact", "expire", "remove_orphans", "waste")

CATALOGS: Dict[str, Catalog] = {
    # A Nessie server keeps its own copy of the table metadata and does not support v3.
    "nessie": Catalog("Nessie", max_format=2, refuses={"remove_orphans": _NESSIE_FILES}, one_step="yes"),
    # Asked for v3. The sink falls back to v2 when the server refuses.
    "polaris": Catalog("Polaris", default_format=3, one_step="yes"),
    # Any other REST catalog: we do not know who reads its tables, so a person has to choose v3.
    "rest": Catalog("REST", one_step="server"),
    # A database that holds the list of tables, as PyIceberg and Iceberg's JDBC catalog keep it.
    "sql": Catalog("SQL", one_step="yes"),
    # Athena's normal engine reads v2 only, and it is the usual reader of these two.
    "glue": Catalog("AWS Glue"),
    "s3tables": Catalog("Amazon S3 Tables", refuses={**{k: _S3T for k in _BY_ITSELF}, **{k: _CLASSES.format("Amazon S3 Tables") for k in _COLD},
                                                       "history": _HISTORY.format("Amazon S3 Tables")}, own_storage=True),
    # Rows can only be changed with deletion vectors, so v2 tables cannot be used at all.
    "unity": Catalog("Unity Catalog", default_format=3, own_storage=True, refuses={
        **{k: _UNITY for k in _BY_ITSELF}, **{k: _CLASSES.format("Unity Catalog") for k in _COLD}, "history": _HISTORY.format("Unity Catalog"),
        "upgrade_v3": "Unity Catalog lets only Databricks upgrade a table to format 3"}),
    # v3 is a preview at Google.
    "biglake": Catalog("Google BigLake", own_storage=True),
}
# Highest format each reader can use. BigQuery's support for v3 is a preview, so it is only used when chosen.
READERS = {"athena": 2, "bigquery": 3}

# Catalogs that the old Python writer could open, and what to use instead.
GONE = {
    "dynamodb": "A DynamoDB catalog is no longer supported: few query engines can read its tables. Use AWS Glue, which "
                "keeps the files where they are: register each table there with the address of its newest metadata file",
    "hive": "A Hive metastore is no longer supported. Use a REST catalog in front of it (Apache Polaris or Gravitino), "
            "AWS Glue or Nessie, and register each table there with the address of its newest metadata file",
}


def kind_of(cfg: Dict[str, Any]) -> str:
    """Many settings describe a server only as a REST catalog, although it has rules of its own."""
    kind = str(cfg.get("catalog_type") or "rest").lower()
    if kind == "rest":
        uri = str(cfg.get("catalog_uri") or "")
        host = urlparse(uri).hostname or ""
        if cfg.get("nessie_ref") or ":19120" in uri:
            kind = "nessie"
        elif "/unity-catalog/" in uri:
            kind = "unity"
        elif host.startswith("s3tables."):
            kind = "s3tables"
        elif host.startswith("biglake."):
            kind = "biglake"
    if kind in GONE:
        raise Unsupported(GONE[kind])
    if kind not in CATALOGS:
        raise Unsupported(f"catalog_type '{kind}' is not supported by the lake writer. "
                          f"Use {', '.join(sorted(CATALOGS))}")
    return kind


def format_of(kind: str, cfg: Dict[str, Any]) -> Dict[str, int]:
    """The format of new tables, and the highest one a person may choose."""
    rules, readers = CATALOGS[kind], cfg.get("readers")
    if readers is not None and (not isinstance(readers, list) or set(readers) - set(READERS)):
        raise Unsupported(f"readers must be a list of {', '.join(sorted(READERS))}")
    limit = min([int(cfg.get("max_format_version") or rules.max_format), rules.max_format,
                 *(READERS[r] for r in readers or ())])
    default = rules.default_format
    if kind in ("glue", "s3tables") and readers is not None and "athena" not in readers:
        default = 3
    if "bigquery" in (readers or ()):
        default = 2 if kind != "unity" else 3
    chosen = min(int(cfg.get("format_version") or default), limit)
    if kind == "unity" and chosen < 3:
        raise Unsupported("Unity Catalog takes changed rows only in tables of format 3. Choose format 3, "
                          "which Athena cannot read")
    return {"format_version": max(chosen, 2), "max_format_version": limit}


def refusal(kind: str, job: str) -> Optional[str]:
    return CATALOGS[kind].refuses.get(job)


def s3tables(cfg: Dict[str, Any], out: Dict[str, Any]) -> None:
    found = re.fullmatch(r"arn:(aws[a-z-]*):s3tables:([a-z0-9-]+):\d{12}:bucket/[a-z0-9.-]+", out["warehouse"])
    if not found:
        raise Unsupported("the warehouse must be the ARN of a table bucket: "
                          "arn:aws:s3tables:<region>:<account>:bucket/<name>")
    region = found[2]
    suffix = "amazonaws.com.cn" if found[1] == "aws-cn" else "amazonaws.com"
    out["aws"]["region"] = region
    out["uri"] = address("Catalog", cfg.get("catalog_uri") or f"https://s3tables.{region}.{suffix}/iceberg")
    out["properties"].update({"s3.region": region, "rest.sigv4-enabled": "true", "rest.signing-region": region,
                              "rest.signing-name": "s3tables"})


def unity(cfg: Dict[str, Any], out: Dict[str, Any]) -> None:
    """``catalog_uri`` is the workspace address, with or without the API path. ``warehouse`` is the
    name of the catalog in Unity Catalog. Storage keys come from it, and last an hour."""
    at = urlparse(str(cfg.get("catalog_uri") or ""))
    if at.scheme != "https" or not at.hostname:
        raise Unsupported("the address of the Databricks workspace is missing: https://<workspace>")
    if not out["warehouse"]:
        raise Unsupported("the warehouse must be the name of a catalog in Unity Catalog")
    root = address("Workspace", f"https://{at.netloc}")
    out["uri"], out["aws"] = f"{root}/api/2.1/unity-catalog/iceberg-rest", {}
    out["properties"] = _signin(cfg, scope="all-apis", token_uri=f"{root}/oidc/v1/token")


def biglake(cfg: Dict[str, Any], out: Dict[str, Any]) -> None:
    """``warehouse`` is ``gs://<bucket>`` or ``bl://projects/<project>/catalogs/<catalog>``."""
    project = cfg.get("gcp_project_id")
    if not project:
        raise Unsupported("the Google Cloud project is missing (gcp_project_id)")
    if not out["warehouse"].startswith(("gs://", "bl://")):
        raise Unsupported("the warehouse must be gs://<bucket> or bl://projects/<project>/catalogs/<catalog>")
    out["uri"], out["aws"] = address("Catalog", cfg.get("catalog_uri") or BIGLAKE_URI), {}
    at = urlparse(out["uri"])  # our token for Google goes there
    if at.scheme != "https" or at.port not in (None, 443) or "@" in at.netloc or not _BIGLAKE_HOST.fullmatch(at.hostname or ""):
        raise Unsupported(f"the address of a BigLake catalog must be Google's own: {BIGLAKE_URI}")
    out["properties"] = {"rest.auth.type": "google", "header.x-goog-user-project": str(project)}
    key = cfg.get("gcp_credentials_json")
    if not key and not settings.LAKE_OWN_IDENTITY:
        raise Unsupported(NO_IDENTITY)
    if key:
        text = service_account(key)
        out["properties"].update({"gcp.auth.credentials-json": text, "gcs.jsonkey": text})


def service_account(key: Any) -> str:
    """Only plain service account keys: other kinds can name any address, or a program, to get a token from."""
    try:
        data = json.loads(key) if isinstance(key, str) else key
        good = data["type"] == "service_account" and data["token_uri"] == GOOGLE_TOKEN_URI
    except (ValueError, TypeError, KeyError):
        good = False
    if not good:
        raise Unsupported("gcp_credentials_json is not the key file of a Google service account")
    return json.dumps(data)


def sql(cfg: Dict[str, Any], out: Dict[str, Any]) -> None:
    """The name of the catalog is part of every row in the database, so another name shows other tables."""
    uri = str(cfg.get("sql_catalog_uri") or "")
    scheme = uri.split("://", 1)[0].split("+", 1)[0].lower()
    if not uri:
        raise Unsupported("the address of the catalog's database is missing (sql_catalog_uri)")
    if scheme not in ("postgres", "postgresql", "mysql", "mariadb"):
        raise Unsupported("the SQL catalog must be in PostgreSQL, MySQL or MariaDB: "
                          "postgresql://user:password@host:5432/database")
    _database(uri, scheme)
    if not out["warehouse"].startswith("s3://"):
        raise Unsupported("a SQL catalog needs the place of its tables as warehouse: s3://<bucket>/<folder>")
    out["uri"] = uri


# Other options could name another server, a socket or files of the machine that connects.
_SQL_OPTIONS = {"postgres": {"sslmode", "connect_timeout", "application_name"}, "mysql": {"charset", "ssl", "ssl_mode"}}


def _database(uri: str, scheme: str) -> None:
    kind = "postgres" if scheme.startswith("postgres") else "mysql"
    try:
        at = urlparse(uri)
        host, port = at.hostname or "", at.port or (5432 if kind == "postgres" else 3306)
        if not host or "," in at.netloc.rpartition("@")[2]:
            raise ValueError
        addresses.check_literal(host, port)
    except addresses.BlockedAddress as exc:
        raise Unsupported(f"Database of the catalog: {exc}") from None
    except ValueError:  # its text could repeat the password
        raise Unsupported(f"the address of the catalog's database must look like {scheme}://user:password@host:{'5432' if kind == 'postgres' else '3306'}/database") from None
    other = {k for k, _ in parse_qsl(at.query, keep_blank_values=True)} - _SQL_OPTIONS[kind]
    if other or at.fragment:
        raise Unsupported(f"the address of the catalog's database may have only these options: {', '.join(sorted(_SQL_OPTIONS[kind]))}")


def rest(kind: str, cfg: Dict[str, Any], out: Dict[str, Any]) -> None:
    uri = str((cfg.get("nessie_uri") if kind == "nessie" else None) or cfg.get("catalog_uri") or "")
    if not uri:
        raise Unsupported("the destination has no catalog address")
    if kind == "nessie":
        uri = _nessie_uri(uri, str(cfg.get("nessie_ref") or ""))
        # Nessie knows warehouses by the name in its own settings, not by their address.
        out["warehouse"] = cfg.get("nessie_warehouse") or ""
    if kind == "polaris" and not out["warehouse"]:
        raise Unsupported("the warehouse must be the name of a catalog in Polaris")
    out["uri"] = address("Catalog", uri)
    out["properties"].update(_signin(cfg, scope="PRINCIPAL_ROLE:ALL" if kind == "polaris" else None))
    if cfg.get("rest_sigv4"):
        out["properties"].update(clean({
            "rest.sigv4-enabled": "true", "rest.signing-region": out["aws"].get("region"),
            "rest.signing-name": cfg.get("rest_signing_name") or "glue"}))


def _signin(cfg: Dict[str, Any], scope: Optional[str] = None, token_uri: Optional[str] = None) -> Dict[str, str]:
    secret = str(cfg.get("catalog_credential") or cfg.get("catalog_oauth_token") or "")
    # "id:secret" is exchanged for a token; anything else already is one.
    exchanged = ":" in secret
    if cfg.get("catalog_oauth_uri"):
        address("Sign-in of the catalog", cfg["catalog_oauth_uri"])
    return clean({"credential" if exchanged else "token": secret, "scope": cfg.get("catalog_scope") or scope,
                  "oauth2-server-uri": cfg.get("catalog_oauth_uri") or (token_uri if exchanged else None)})


def _nessie_uri(raw: str, ref: str) -> str:
    """Nessie's Iceberg REST root. Older settings hold its own API address (``/api/v2``)."""
    root = re.sub(r"/(api/v\d+|iceberg)(/.*)?$", "", raw.rstrip("/"))
    return f"{root}/iceberg/" if ref in ("", "main") else f"{root}/iceberg/{ref}/"


def clean(values: Dict[str, Any]) -> Dict[str, str]:
    return {k: str(v) for k, v in values.items() if v not in (None, "")}
