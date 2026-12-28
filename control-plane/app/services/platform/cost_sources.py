"""Chooses the client of a warehouse login."""
from __future__ import annotations

from typing import Any, Dict

from app.services.platform.cost_bigquery import BigQuery
from app.services.platform.cost_client import Client
from app.services.platform.cost_databricks import Databricks
from app.services.platform.cost_redshift import Redshift, RedshiftServerless
from app.services.platform.cost_snowflake import Snowflake
from app.services.platform.cost_trino import Trino

CLIENTS = {"snowflake": Snowflake, "databricks": Databricks, "bigquery": BigQuery, "trino": Trino,
           "redshift": Redshift, "redshift_serverless": RedshiftServerless}
ENGINES = tuple(CLIENTS)
HAS_IDLE_TIME = ("snowflake", "databricks")


def connect(engine: str, config: Dict[str, Any]) -> Client:
    return CLIENTS[engine](config)
