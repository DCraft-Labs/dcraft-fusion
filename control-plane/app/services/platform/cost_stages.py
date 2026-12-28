"""What happens to a query that goes to a warehouse directly, past the gateway: what is stopped before
it runs, what while it runs, and what is only seen afterwards.

``by`` says who stops it: "us" when the guard of the login is set to stop queries, "warehouse" when an
administrator has set that limit there. Nothing here is on by itself.
"""
from __future__ import annotations

from typing import Dict, List, Tuple

Stage = List[Tuple[str, str]]

_LATE = ("us", "Queries that end between two looks, and changes to data unless they are included.")
_TIME = ("us", "Queries that run longer than the limit, at the next look.")

STAGES: Dict[str, Dict[str, Stage]] = {
    "snowflake": {
        "before": [("warehouse", "Every new query on a warehouse whose resource monitor has used up its credits, when the monitor is set to suspend.")],
        "during": [_TIME,
                   ("us", "Queries over the limit on data, by the bytes that Snowflake reports so far."),
                   ("us", "Queries over a limit on money, by the time they ran and the size of the warehouse. An estimate."),
                   ("warehouse", "Queries longer than STATEMENT_TIMEOUT_IN_SECONDS."),
                   ("warehouse", "Everything on the warehouse, when the resource monitor is set to suspend immediately.")],
        "after": [_LATE, ("us", "The cost of each query. Snowflake reports it up to 8 hours later.")],
    },
    "databricks": {
        "before": [],
        "during": [("us", "Queries that run longer than the limit, at the next look. Databricks documents this only for queries its API started, so "
                          "we check whether they stopped and raise an alert when not."),
                   ("us", "Queries over a limit on money, once the use per hour of the warehouse is known from its history. An estimate."),
                   ("warehouse", "Queries longer than STATEMENT_TIMEOUT.")],
        "after": [_LATE, ("us", "Most limits on data: the bytes read often come only when the query has ended."),
                  ("warehouse", "Databricks budgets send a message. They stop nothing.")],
    },
    "bigquery": {
        "before": [("warehouse", "Queries that would be billed for more than maximum_bytes_billed. Whoever runs the query must set it."),
                   ("warehouse", "Every query of a person or project that has used up its bytes per day (custom quota).")],
        "during": [_TIME, ("us", "Queries in a reservation over a limit on money, by the slot time used so far."),
                   ("warehouse", "Queries longer than default_query_job_timeout_ms.")],
        "after": [_LATE, ("us", "Limits on data and on money for on demand queries: the bytes often come only at the end. A stopped query can "
                                "still be billed.")],
    },
    "redshift": {
        "before": [],
        "during": [_TIME, ("us", "Queries over the limit on data, by the scan steps that have reported so far."),
                   ("us", "Queries over a limit on money, by the time they ran and the number of nodes. An estimate: the cluster costs the same with "
                          "or without them."),
                   ("warehouse", "Queries longer than statement_timeout, or over a query monitoring rule with the action abort.")],
        "after": [_LATE, ("warehouse", "Usage limits of a cluster cover only Redshift Spectrum, concurrency scaling and data sharing, not ordinary queries.")],
    },
    "redshift_serverless": {
        "before": [("warehouse", "Every new query, once a usage limit in RPU hours is reached and its action is to turn off user queries.")],
        "during": [_TIME, ("us", "Queries over the limit on data, by the scan steps that have reported so far."),
                   ("us", "Queries over a limit on money, by the time they ran and the RPUs in use. An estimate. Needs a superuser login."),
                   ("warehouse", "Queries longer than statement_timeout or max_query_execution_time.")],
        "after": [_LATE, ("us", "The RPU seconds charged. Redshift writes them when the transaction has ended. A stopped query is billed for the time it ran.")],
    },
    "trino": {
        "before": [],
        "during": [_TIME, ("us", "Queries over a limit on data or money, for connectors that report the bytes read."),
                   ("warehouse", "Queries over query.max-execution-time or query.max-scan-physical-bytes.")],
        "after": [_LATE, ("us", "Finished queries, as long as the coordinator remembers them.")],
    },
}
GATEWAY = ("Queries that go through the SQL gateway are checked before they start. The gateway runs them on the lake with Trino or DuckDB, "
           "never in the warehouse.")


def of(engine: str) -> Dict[str, List[Dict[str, str]]]:
    return {stage: [{"by": by, "what": what} for by, what in found] for stage, found in STAGES[engine].items()}
