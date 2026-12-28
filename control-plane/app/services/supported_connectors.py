"""The database and lake types the workers can really read from and write to."""
from typing import Tuple

from fastapi import HTTPException, status

from app.connectors import types
from app.models.connector import ConnectorDefinition

SUPPORTED = {
    "source": ("postgres", "postgresql", "mysql", "mariadb", "mongodb") + types("source"),
    "destination": ("postgres", "postgresql", "iceberg") + types("destination"),
}
# Stored as destinations because they are logins, but only their query history is read.
QUERY_HISTORY = ("snowflake", "databricks", "trino", "bigquery", "redshift", "redshift_serverless")


def require_supported(connector: ConnectorDefinition, also: Tuple[str, ...] = ()) -> None:
    allowed = SUPPORTED.get(connector.category, ())
    if connector.connector_type not in allowed + also:
        raise HTTPException(
            status.HTTP_422_UNPROCESSABLE_ENTITY,
            f"{connector.connector_name} cannot be used as a {connector.category}: no worker supports "
            f"'{connector.connector_type}'. Choose one of: {', '.join(allowed)}.",
        )
