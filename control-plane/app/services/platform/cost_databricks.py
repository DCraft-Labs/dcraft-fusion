"""Databricks over its REST API and system tables.

Sources, checked 2026-12-25 on docs.databricks.com: "List Queries" and "Statement Execution"
of the workspace API; system.query.history, system.billing.usage, system.compute.warehouses
and system.compute.warehouse_events.
"""
from __future__ import annotations

import re
import time
from datetime import datetime
from typing import Any, Dict, Iterator, List

from app.services.platform.cost_client import (
    MAX_SQL, PAGE, WAIT_SECONDS, Client, OwnLimit, PastQuery, Place, PlaceHour, RunningQuery, SourceError, moment, need, number,
    pages, secret, send, whole,
)

_USAGE = """
  SELECT usage_metadata.warehouse_id AS warehouse_id, date_trunc('HOUR', usage_start_time) AS hour,
         sum(usage_quantity) AS dbus
  FROM system.billing.usage
  WHERE usage_unit = 'DBU' AND usage_metadata.warehouse_id IS NOT NULL
    AND usage_date >= date(timestamp_millis(:since)) AND usage_start_time >= date_trunc('HOUR', timestamp_millis(:since))
  GROUP BY 1, 2"""

# Databricks gives no cost per query. The DBUs of a warehouse in one hour are divided among
# the queries that started in it, by their total task time. Idle time is thereby included.
_HISTORY = f"""
WITH q AS (
  SELECT statement_id, start_time, executed_by, statement_text, total_duration_ms, read_bytes, execution_status,
         compute.warehouse_id AS warehouse_id, date_trunc('HOUR', start_time) AS hour, to_json(query_tags) AS tags,
         coalesce(total_task_duration_ms, 0) AS work
  FROM system.query.history
  WHERE start_time >= date_trunc('HOUR', timestamp_millis(:since)) AND end_time IS NOT NULL),
h AS (SELECT warehouse_id, hour, sum(work) AS work FROM q GROUP BY warehouse_id, hour),
u AS ({_USAGE})
SELECT q.statement_id, unix_millis(q.start_time), lower(q.executed_by), left(q.statement_text, {MAX_SQL}),
       q.total_duration_ms, q.read_bytes, u.dbus * q.work / nullif(h.work, 0), q.execution_status <> 'FINISHED',
       NULL, left(nullif(q.tags, '{{}}'), 255), q.warehouse_id, NULL
FROM q LEFT JOIN h ON h.warehouse_id = q.warehouse_id AND h.hour = q.hour
       LEFT JOIN u ON u.warehouse_id = q.warehouse_id AND u.hour = q.hour
WHERE q.start_time >= timestamp_millis(:since)
ORDER BY q.start_time, q.statement_id
LIMIT {PAGE}"""

# Databricks does not report idle time. It is worked out by the minute: the minutes a warehouse
# was up, less the minutes in which a query ran. Usage arrives up to twelve hours late.
_HOURS = f"""
WITH u AS ({_USAGE}),
e AS (
  SELECT warehouse_id, event_type, event_time,
         lead(event_time) OVER (PARTITION BY warehouse_id ORDER BY event_time) AS until
  FROM system.compute.warehouse_events
  WHERE event_type IN ('STARTING', 'RUNNING', 'STOPPING', 'STOPPED')
    AND event_time >= timestamp_millis(:since) - INTERVAL 7 DAYS),
up AS (
  SELECT warehouse_id, date_trunc('HOUR', m) AS hour, count(DISTINCT m) AS minutes
  FROM e LATERAL VIEW explode(sequence(date_trunc('MINUTE', event_time),
                                       date_trunc('MINUTE', coalesce(until, current_timestamp())), INTERVAL 1 MINUTE)) x AS m
  WHERE event_type = 'RUNNING' GROUP BY 1, 2),
q AS (
  SELECT compute.warehouse_id AS warehouse_id, start_time, end_time FROM system.query.history
  WHERE compute.warehouse_id IS NOT NULL AND end_time IS NOT NULL AND start_time >= timestamp_millis(:since) - INTERVAL 1 DAY),
busy AS (
  SELECT warehouse_id, date_trunc('HOUR', m) AS hour, count(DISTINCT m) AS minutes
  FROM q LATERAL VIEW explode(sequence(date_trunc('MINUTE', start_time), date_trunc('MINUTE', end_time), INTERVAL 1 MINUTE)) x AS m
  GROUP BY 1, 2)
SELECT u.warehouse_id, unix_millis(u.hour), u.dbus, up.minutes, coalesce(busy.minutes, 0)
FROM u LEFT JOIN up ON up.warehouse_id = u.warehouse_id AND up.hour = u.hour
       LEFT JOIN busy ON busy.warehouse_id = u.warehouse_id AND busy.hour = u.hour
WHERE u.hour <= current_timestamp() - INTERVAL 12 HOURS"""

_PLACES = """
SELECT warehouse_id, warehouse_name, warehouse_size, auto_stop_minutes FROM system.compute.warehouses
WHERE delete_time IS NULL
QUALIFY row_number() OVER (PARTITION BY warehouse_id ORDER BY change_time DESC) = 1"""


class Databricks(Client):
    def __init__(self, config: Dict[str, Any], **http: Any):
        host = need(config, "host").removeprefix("https://").rstrip("/")
        if not re.fullmatch(r"[A-Za-z0-9.-]+", host):
            raise SourceError("The Databricks host is not valid", retry=False)
        self.warehouse = (str(config.get("warehouse_id") or "").strip()
                          or need(config, "http_path").rstrip("/").split("/")[-1])
        self.base = f"https://{host}/api/2.0/sql"
        super().__init__(config, headers={"Authorization": f"Bearer {secret(config, 'access token')}"}, **http)

    def _ask(self, sql: str, since: int = 0) -> List[List[Any]]:
        parameters = [{"name": "since", "value": str(since), "type": "BIGINT"}] if ":since" in sql else []
        base = f"{self.base}/statements"
        got = send(self.http, "POST", base, json={
            "statement": sql, "warehouse_id": self.warehouse, "wait_timeout": "30s", "on_wait_timeout": "CONTINUE",
            "disposition": "INLINE", "format": "JSON_ARRAY", "parameters": parameters}).json()
        deadline = time.monotonic() + WAIT_SECONDS
        while got["status"]["state"] in ("PENDING", "RUNNING"):
            if time.monotonic() > deadline:
                raise SourceError("Databricks took too long to answer")
            time.sleep(2)
            got = send(self.http, "GET", f"{base}/{got['statement_id']}").json()
        if got["status"]["state"] != "SUCCEEDED":
            code = (got["status"].get("error") or {}).get("error_code", "unknown error")
            raise SourceError(f"Databricks could not read its system tables ({code})",
                              retry=code in ("TEMPORARILY_UNAVAILABLE", "INTERNAL_ERROR"))
        result = got.get("result") or {}
        rows = list(result.get("data_array") or [])
        while result.get("next_chunk_index"):
            result = send(self.http, "GET",
                          f"{base}/{got['statement_id']}/result/chunks/{result['next_chunk_index']}").json()
            rows += result.get("data_array") or []
        return rows

    def history(self, since: datetime) -> Iterator[List[PastQuery]]:
        return pages(lambda start: self._ask(_HISTORY, start), since)

    def running(self) -> List[RunningQuery]:
        """Reads the list of queries, which needs no warehouse."""
        out: List[RunningQuery] = []
        params: Dict[str, Any] = {"filter_by.statuses": "RUNNING", "include_metrics": "true", "max_results": 1000}
        for _ in range(20):
            got = send(self.http, "GET", f"{self.base}/history/queries", params=params).json()
            for q in got.get("res") or []:
                started = whole(q.get("query_start_time_ms"))
                if q.get("status") != "RUNNING" or not started:
                    continue
                out.append(RunningQuery(
                    external_id=q["query_id"], started_at=moment(started),
                    running_ms=max(int(time.time() * 1000) - started, 0),
                    subject=(q.get("executed_as_user_name") or q.get("user_name") or "").lower() or None,
                    sql=(q.get("query_text") or "")[:MAX_SQL], reads=q.get("statement_type") == "SELECT",
                    place=q.get("warehouse_id"), bytes_scanned=whole((q.get("metrics") or {}).get("read_bytes"))))
            if not got.get("has_next_page") or not got.get("next_page_token"):
                break
            params["page_token"] = got["next_page_token"]
        return out

    def cancel(self, query: RunningQuery, reason: str) -> None:
        """Documented for statements of this API. For queries from elsewhere Databricks documents
        only the button in its console, so the next look checks whether it worked."""
        if not re.fullmatch(r"[0-9A-Za-z-]{1,64}", query.external_id):
            raise SourceError("The query ID is not valid", retry=False)
        send(self.http, "POST", f"{self.base}/statements/{query.external_id}/cancel")

    def own_limits(self) -> List[OwnLimit]:
        title = "Longest time a query may run"
        try:
            got = send(self.http, "GET", f"{self.base}/config/warehouses").json()
        except SourceError as exc:
            if exc.retry:
                raise
            return [OwnLimit(title, None, "Only an administrator of the workspace may see it.")]
        pairs = (got.get("sql_configuration_parameters") or {}).get("configuration_pairs") or []
        seconds = whole(next((p.get("value") for p in pairs if str(p.get("key")).upper() == "STATEMENT_TIMEOUT"), None))
        return [OwnLimit(title, bool(seconds), f"{seconds / 60:g} minutes, unless a session sets its own." if seconds else
                         "Not set for the workspace. Databricks' default is 2 days.")]

    def places(self) -> List[Place]:
        return [Place(place=r[0], name=r[1] or r[0], size=r[2], auto_stop_seconds=(whole(r[3]) or 0) * 60 or None)
                for r in self._ask(_PLACES)]

    def hours(self, since: datetime) -> List[PlaceHour]:
        out = []
        for place, hour, dbus, up, busy in self._ask(_HOURS, int(since.timestamp() * 1000)):
            units, minutes = number(dbus) or 0.0, whole(up)
            # Without an event we do not know how long it was up, so nothing is claimed.
            idle = None if not minutes else units * max(0.0, 1 - (whole(busy) or 0) / minutes)
            out.append(PlaceHour(place=place, hour=moment(hour), units=units, idle_units=idle))
        return out
