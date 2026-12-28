"""BigQuery over its REST API.

Sources, checked 2026-12-25 on docs.cloud.google.com: INFORMATION_SCHEMA.JOBS, jobs.query,
jobs.getQueryResults, jobs.list, jobs.cancel; developers.google.com for the service account token.
"""
from __future__ import annotations

import json
import re
import time
from datetime import datetime
from typing import Any, Dict, Iterator, List
from urllib.parse import quote

from app.services.platform.cost_client import (
    MAX_SQL, PAGE, WAIT_SECONDS, Client, OwnLimit, PastQuery, RunningQuery, SourceError, moment, pages, secret, send, whole,
)

API = "https://bigquery.googleapis.com/bigquery/v2/projects"
TOKEN = "https://oauth2.googleapis.com/token"  # never the address inside the key file
SCOPE = "https://www.googleapis.com/auth/bigquery"
MOST_BYTES = 50 * 10**9  # our own question may not cost more than this

# A script is left out, because its row adds up its child jobs, which are listed too. Bytes
# billed count only without a reservation; with one, the project pays for slots.
_HISTORY = """
SELECT job_id, UNIX_MILLIS(start_time), LOWER(user_email), LEFT(query, {sql}),
       TIMESTAMP_DIFF(end_time, start_time, MILLISECOND), total_bytes_processed, total_slot_ms / 3600000,
       error_result IS NOT NULL, NULL,
       (SELECT LEFT(STRING_AGG(CONCAT(l.key, ':', l.value) ORDER BY l.key), 255) FROM UNNEST(labels) AS l),
       project_id, IF(reservation_id IS NULL, total_bytes_billed, NULL)
FROM `region-{region}`.INFORMATION_SCHEMA.JOBS_BY_PROJECT
WHERE creation_time >= TIMESTAMP_SUB(TIMESTAMP_MILLIS(@since), INTERVAL 1 DAY) AND start_time >= TIMESTAMP_MILLIS(@since)
  AND state = 'DONE' AND job_type = 'QUERY' AND IFNULL(statement_type, '') != 'SCRIPT'
ORDER BY start_time, job_id
LIMIT {page}"""


class BigQuery(Client):
    def __init__(self, config: Dict[str, Any], **http: Any):
        try:
            self.key = json.loads(secret(config, "service account key"))
            self.email, self.private = self.key["client_email"], self.key["private_key"]
        except (ValueError, KeyError, TypeError):
            raise SourceError("The service account key must be the whole JSON file", retry=False) from None
        self.project = str(config.get("project") or self.key.get("project_id") or "").strip()
        self.location = str(config.get("location") or "US").strip()
        if not re.fullmatch(r"[a-z0-9.:-]+", self.project):
            raise SourceError("The project ID is not valid", retry=False)
        if not re.fullmatch(r"[A-Za-z0-9-]+", self.location):
            raise SourceError("The location is not valid", retry=False)
        super().__init__(config, **http)
        self._token, self._until = "", 0.0

    def _headers(self) -> Dict[str, str]:
        if time.time() > self._until - 120:
            from jose import jwt

            now = int(time.time())
            try:
                signed = jwt.encode({"iss": self.email, "scope": SCOPE, "aud": TOKEN, "iat": now, "exp": now + 3600},
                                    self.private, "RS256")
            except Exception:  # noqa: BLE001 - the cause could contain the key
                raise SourceError("The private key in the service account key could not be read", retry=False) from None
            got = send(self.http, "POST", TOKEN, data={
                "grant_type": "urn:ietf:params:oauth:grant-type:jwt-bearer", "assertion": signed}).json()
            self._token, self._until = got["access_token"], now + int(got.get("expires_in") or 3600)
        return {"Authorization": f"Bearer {self._token}"}

    def _get(self, path: str, **params: Any) -> Dict[str, Any]:
        return send(self.http, "GET", f"{API}/{self.project}/{path}", headers=self._headers(), params=params).json()

    def _ask(self, sql: str, since: int) -> List[List[Any]]:
        got = send(self.http, "POST", f"{API}/{self.project}/queries", headers=self._headers(), json={
            "query": sql, "useLegacySql": False, "location": self.location, "timeoutMs": 30000,
            "maximumBytesBilled": str(MOST_BYTES), "parameterMode": "NAMED",
            "queryParameters": [{"name": "since", "parameterType": {"type": "INT64"},
                                 "parameterValue": {"value": str(since)}}]}).json()
        job = got["jobReference"]
        path = f"queries/{quote(job['jobId'], safe='')}"
        where = {"location": job.get("location") or self.location}
        deadline = time.monotonic() + WAIT_SECONDS
        while not got.get("jobComplete"):
            if time.monotonic() > deadline:
                raise SourceError("BigQuery took too long to answer")
            got = self._get(path, timeoutMs=30000, **where)
        rows = list(got.get("rows") or [])
        while got.get("pageToken"):
            got = self._get(path, pageToken=got["pageToken"], **where)
            rows += got.get("rows") or []
        return [[cell.get("v") for cell in row["f"]] for row in rows]

    def history(self, since: datetime) -> Iterator[List[PastQuery]]:
        sql = _HISTORY.format(sql=MAX_SQL, region=self.location.lower(), page=PAGE)
        return pages(lambda start: self._ask(sql, start), since)

    def running(self) -> List[RunningQuery]:
        """Lists the jobs, which is not a query and so is not billed."""
        out: List[RunningQuery] = []
        params: Dict[str, Any] = {"allUsers": "true", "stateFilter": "running", "projection": "full", "maxResults": 1000}
        for _ in range(20):
            got = self._get("jobs", **params)
            for job in got.get("jobs") or []:
                stats, setup = job.get("statistics") or {}, job.get("configuration") or {}
                query, started = stats.get("query") or {}, whole(stats.get("startTime"))
                kind = query.get("statementType") or ""
                if not setup.get("query") or not started or kind == "SCRIPT":
                    continue
                ref = job["jobReference"]
                reserved = bool(stats.get("reservation_id"))
                out.append(RunningQuery(
                    external_id=ref["jobId"], started_at=moment(started),
                    running_ms=max(int(time.time() * 1000) - started, 0), subject=(job.get("user_email") or "").lower() or None,
                    sql=(setup["query"].get("query") or "")[:MAX_SQL], reads=kind == "SELECT",
                    place=ref.get("projectId") or self.project,
                    bytes_scanned=whole(query.get("totalBytesProcessed") or stats.get("totalBytesProcessed")) or None,
                    units=(whole(stats.get("totalSlotMs")) or 0) / 3_600_000 if reserved else None,
                    address={"location": ref.get("location") or self.location}))
            if not got.get("nextPageToken"):
                break
            params["pageToken"] = got["nextPageToken"]
        return out

    def own_limits(self) -> List[OwnLimit]:
        """What each job sets for itself (maximum_bytes_billed) and quotas cannot be read here."""
        title = "Longest time a query may run"
        try:
            rows = self._ask(f"SELECT option_name, option_value FROM `region-{self.location.lower()}`.INFORMATION_SCHEMA.EFFECTIVE_PROJECT_OPTIONS", 0)
        except SourceError as exc:
            if exc.retry:
                raise
            return [OwnLimit(title, None, "The login may not see the options of the project (bigquery.config.get).")]
        ms = whole(dict((r[0], r[1]) for r in rows).get("default_query_job_timeout_ms"))
        return [OwnLimit(title, bool(ms), f"{ms / 60_000:g} minutes, unless a job sets its own." if ms else
                         "Not set for the project. BigQuery's default is 6 hours."),
                OwnLimit("Most bytes per query and per day", None, "Not visible here. maximum_bytes_billed is set by each job, the quotas in the console.")]

    def cancel(self, query: RunningQuery, reason: str) -> None:
        send(self.http, "POST", f"{API}/{self.project}/jobs/{quote(query.external_id, safe='')}/cancel",
             headers=self._headers(), params={"location": query.address.get("location", self.location)})
