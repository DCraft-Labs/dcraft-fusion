"""The limits a warehouse has itself, as exact commands for its administrator.

They act before or while a query runs, without the delay of our looks, and also when we are
away. We never run them: they change the customer's account.
"""
from __future__ import annotations

from typing import Any, Dict, List, Optional

from app.services.platform.cost_limits import Limits

DOCS = {
    "snowflake": "https://docs.snowflake.com/en/user-guide/resource-monitors",
    "databricks": "https://docs.databricks.com/aws/en/sql/language-manual/parameters/statement_timeout",
    "bigquery": "https://docs.cloud.google.com/bigquery/docs/best-practices-costs",
    "redshift": "https://docs.aws.amazon.com/redshift/latest/dg/r_statement_timeout.html",
    "redshift_serverless": "https://docs.aws.amazon.com/redshift/latest/mgmt/serverless-workgroup-max-rpu.html",
    "trino": "https://trino.io/docs/current/admin/properties-query-management.html",
}


def _item(title: str, who: str, effect: str, command: str) -> Dict[str, str]:
    return {"title": title, "who": who, "effect": effect, "command": command}


def _name(value: Any, fallback: str) -> str:
    return '"' + str(value).replace('"', '""') + '"' if value else fallback


def controls(engine: str, config: Dict[str, Any], limits: Limits, warehouses: List[str]) -> List[Dict[str, str]]:
    seconds = int((limits.max_minutes or 60) * 60)
    return {"snowflake": _snowflake, "databricks": _databricks, "bigquery": _bigquery, "trino": _trino,
            "redshift": _redshift, "redshift_serverless": _serverless}[engine](
        config, limits, seconds, warehouses)


def _snowflake(config: Dict[str, Any], limits: Limits, seconds: int, warehouses: List[str]) -> List[Dict[str, str]]:
    names = [_name(w, "") for w in warehouses] or ["<warehouse>"]
    role = _name(config.get("role"), "<role of this login>")
    return [
        _item("Let this login see and stop queries", "ACCOUNTADMIN",
              "MONITOR shows the queries of everyone on the warehouse. OPERATE allows to stop them. OPERATE also allows to "
              "start and suspend the warehouse.",
              "\n".join(f"GRANT MONITOR, OPERATE ON WAREHOUSE {n} TO ROLE {role};" for n in names)),
        _item("Longest time a query may run", "Role with MODIFY on the warehouse",
              "Snowflake stops the query itself, also while we do not look. The time includes waiting in the queue.",
              "\n".join(f"ALTER WAREHOUSE {n} SET STATEMENT_TIMEOUT_IN_SECONDS = {seconds};" for n in names)),
        _item("Most credits in a month", "ACCOUNTADMIN",
              "Warns at 80 percent. At 100 percent the warehouses finish what runs and then start no more queries. "
              "Set your own number of credits.",
              "CREATE RESOURCE MONITOR cost_limit WITH CREDIT_QUOTA = <credits> FREQUENCY = MONTHLY START_TIMESTAMP = IMMEDIATELY\n"
              "  TRIGGERS ON 80 PERCENT DO NOTIFY ON 100 PERCENT DO SUSPEND;\n"
              + "\n".join(f"ALTER WAREHOUSE {n} SET RESOURCE_MONITOR = cost_limit;" for n in names)),
    ]


def _databricks(config: Dict[str, Any], limits: Limits, seconds: int, warehouses: List[str]) -> List[Dict[str, str]]:
    return [
        _item("Longest time a query may run, for the whole workspace", "Workspace administrator",
              "Databricks stops the query itself, also while we do not look. A session can set its own value.",
              f"Settings > Compute > SQL warehouses > Manage > SQL configuration parameters:\nSTATEMENT_TIMEOUT {min(seconds, 172800)}"),
        _item("Let this login see and stop queries", "Owner of the warehouse",
              "With CAN VIEW the queries of others can be read. Databricks does not document which right is needed to stop "
              "them, or that its API stops queries started elsewhere. We check after each request and report when it did not work.",
              "SQL warehouses > (warehouse) > Permissions: give the user of this login CAN MANAGE"),
    ]


def _bigquery(config: Dict[str, Any], limits: Limits, seconds: int, warehouses: List[str]) -> List[Dict[str, str]]:
    project = str(config.get("project") or "PROJECT_ID")
    region = str(config.get("location") or "US").lower()
    most: Optional[int] = limits.max_bytes
    timeout = min(max(seconds, 300), 172800) * 1000
    return [
        _item("Most bytes one query may be billed for", "Whoever runs the query",
              "BigQuery refuses the query before it runs, so it costs nothing. This is the better limit on data, but each "
              "job, tool or connection must set it.",
              f"bq query --maximum_bytes_billed={most or 10**12} --use_legacy_sql=false '<query>'"),
        _item("Most bytes per day", "roles/servicemanagement.quotaAdmin",
              "BigQuery refuses queries once the project or the user has read this much in a day.",
              "IAM & Admin > Quotas & System Limits > BigQuery API:\nQueryUsagePerDay and QueryUsagePerUserPerDay (in TiB)"),
        _item("Longest time a query may run", "roles/bigquery.admin",
              "BigQuery stops the query itself. It can be 5 minutes at the least. A stopped query can still cost money.",
              f"ALTER PROJECT `{project}` SET OPTIONS (\n  `region-{region}.default_query_job_timeout_ms` = {timeout}\n);"),
        _item("Let this login see and stop queries", "Project administrator",
              "Resource Viewer lists the jobs of everyone. Stopping jobs of others needs bigquery.jobs.update, which is in "
              "BigQuery Admin; a role of your own with only that permission is safer.",
              f"gcloud projects add-iam-policy-binding {project} --member=serviceAccount:<service account> --role=roles/bigquery.jobUser\n"
              f"gcloud projects add-iam-policy-binding {project} --member=serviceAccount:<service account> --role=roles/bigquery.resourceViewer"),
    ]


def _redshift(config: Dict[str, Any], limits: Limits, seconds: int, warehouses: List[str]) -> List[Dict[str, str]]:
    user = _name(config.get("username"), "<user of this login>")
    out = [
        _item("Longest time a query may run", "Superuser",
              "Redshift stops the query itself, also while we do not look. The time includes waiting in the queue. A session can set its own value.",
              f"ALTER USER <user> SET statement_timeout TO {seconds * 1000};"),
        _item("Let this login see and stop queries", "Superuser",
              "SYSLOG ACCESS UNRESTRICTED shows the queries of everyone. sys:operator may cancel them; it may also vacuum and analyze tables.",
              f"ALTER USER {user} WITH SYSLOG ACCESS UNRESTRICTED;\nGRANT ROLE sys:operator TO {user};"),
    ]
    if limits.max_bytes:
        out.append(_item("Most data of a query", "Administrator of the cluster, in the WLM configuration of its parameter group",
                         "Redshift stops a query once its scans have read this many blocks of 1 MB, at most 1048575.",
                         '{"rule_name": "cost_limit", "action": "abort",\n "predicate": [{"metric_name": "query_blocks_read", "operator": ">", '
                         f'"value": {min(max(limits.max_bytes // 2**20, 1), 1048575)}}}]}}'))
    return out


def _serverless(config: Dict[str, Any], limits: Limits, seconds: int, warehouses: List[str]) -> List[Dict[str, str]]:
    return [
        _item("Most RPU hours in a period", "Administrator of the workgroup in AWS",
              "Redshift refuses new queries once the workgroup has used this much. Set your own number of RPU hours.",
              "aws redshift-serverless create-usage-limit --resource-arn <ARN of the workgroup> --usage-type serverless-compute \\\n"
              "  --amount <RPU hours> --period monthly --breach-action deactivate"),
        *_redshift(config, limits, seconds, warehouses)[:2],
    ]


def _trino(config: Dict[str, Any], limits: Limits, seconds: int, warehouses: List[str]) -> List[Dict[str, str]]:
    lines = [f"query.max-execution-time={max(seconds, 1)}s"]
    if limits.max_bytes:
        lines.append(f"query.max-scan-physical-bytes={max(limits.max_bytes // 10**6, 1)}MB")
    return [_item("Longest time and most data of a query", "Administrator of Trino, in etc/config.properties of the coordinator",
                  "Trino stops the query itself, also while we do not look. It must be started again to read the file.", "\n".join(lines))]
