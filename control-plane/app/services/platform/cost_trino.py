"""Trino over its HTTP API. Checked against trinodb/trino:483."""
from __future__ import annotations

import re
import time
from datetime import datetime, timezone
from typing import Any, Dict, Iterator, List, Optional

from app.services.platform.cost_client import (
    MAX_SQL, PAGE, Client, OwnLimit, PastQuery, RunningQuery, SourceError, need, secret, send,
)

_SIZES = {"B": 1, "kB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30, "TB": 1 << 40, "PB": 1 << 50}
_TIMES = {"ns": 1e-6, "us": 1e-3, "ms": 1, "s": 1000, "m": 60_000, "h": 3_600_000, "d": 86_400_000}
_ENDED = ("FINISHED", "FAILED")
_WORKING = ("STARTING", "RUNNING", "FINISHING", "BLOCKED")  # not the ones that wait in a queue or are planned


def _measure(value: Any, units: Dict[str, float]) -> Optional[int]:
    found = re.fullmatch(r"([0-9.]+)([A-Za-z]+)", str(value or ""))
    return int(float(found[1]) * units[found[2]]) if found and found[2] in units else None


def _created(stats: Dict[str, Any]) -> datetime:
    return datetime.fromisoformat(re.sub(r"(\.\d{1,6})\d*", r"\1", stats["createTime"]).replace("Z", "+00:00"))


class TrinoError(SourceError):
    def __init__(self, name: str):
        super().__init__(f"Trino refused the question ({name})")
        self.name = name


class Trino(Client):
    def __init__(self, config: Dict[str, Any], **http: Any):
        host = need(config, "host").rstrip("/")
        secure = bool(config.get("ssl_enabled")) or host.startswith("https://")
        host = re.sub(r"^https?://", "", host)
        user = need(config, "username")
        auth = None
        if config.get("password_encrypted"):
            if not secure:
                raise SourceError("Trino accepts a password only over HTTPS; switch SSL on for this login", retry=False)
            auth = (user, secret(config, "password"))
        self.base = f"{'https' if secure else 'http'}://{host}:{config.get('port') or (443 if secure else 8080)}"
        super().__init__(config, auth=auth, headers={"X-Trino-User": user}, **http)

    def _queries(self) -> Iterator[Dict[str, Any]]:
        for q in send(self.http, "GET", f"{self.base}/v1/query").json():
            if (q.get("queryStats") or {}).get("createTime"):
                yield q

    @staticmethod
    def _read(q: Dict[str, Any]) -> Dict[str, Any]:
        stats, session = q["queryStats"], q.get("session") or {}
        return {"external_id": q["queryId"], "started_at": _created(stats), "subject": (session.get("user") or "").lower() or None,
                "sql": (q.get("query") or "")[:MAX_SQL],
                "bytes_scanned": _measure(stats.get("physicalInputDataSize") or stats.get("rawInputDataSize"), _SIZES)}

    def history(self, since: datetime) -> Iterator[List[PastQuery]]:
        """Trino keeps finished queries only in the memory of its coordinator: by default the last
        100, for 15 minutes. Raise ``query.max-history`` and ``query.min-expire-age``, and import
        more often than that."""
        rows = []
        for q in self._queries():
            if q.get("state") in _ENDED and _created(q["queryStats"]) >= since:
                session = q.get("session") or {}
                tags = ",".join(session.get("clientTags") or []) or session.get("source")
                rows.append(PastQuery(**self._read(q), duration_ms=_measure(q["queryStats"].get("elapsedTime"), _TIMES),
                                      units=None, failed=q["state"] == "FAILED", tag=(tags or "")[:255] or None))
        for i in range(0, len(rows), PAGE):
            yield rows[i:i + PAGE]

    def running(self) -> List[RunningQuery]:
        return [RunningQuery(**self._read(q), reads=q.get("queryType") == "SELECT",
                             running_ms=_measure(q["queryStats"].get("executionTime"), _TIMES)
                             or int((datetime.now(timezone.utc) - _created(q["queryStats"])).total_seconds() * 1000))
                for q in self._queries() if q.get("state") in _WORKING]

    def own_limits(self) -> List[OwnLimit]:
        out = []
        for title, name in (("Longest time a query may run", "query_max_execution_time"), ("Most data a query may read", "query_max_scan_physical_bytes")):
            rows = self._run(f"SHOW SESSION LIKE '{name}'")
            value = str(rows[0][1] or "") if rows else ""
            on = bool(value) and value != "100.00d"
            out.append(OwnLimit(title, on, f"{value}, unless a session sets its own." if on else "No limit is set."))
        return out

    def _run(self, sql: str) -> List[List[Any]]:
        got, rows = send(self.http, "POST", f"{self.base}/v1/statement", content=sql.encode()).json(), []
        deadline = time.monotonic() + 30
        while True:
            rows += got.get("data") or []
            if got.get("error"):
                raise TrinoError(got["error"].get("errorName") or "unknown error")
            if not got.get("nextUri"):
                return rows
            if time.monotonic() > deadline:
                raise SourceError("Trino took too long to answer")
            path = "/v1/statement/" + got["nextUri"].split("/v1/statement/", 1)[1]  # only ever the host of the login
            got = send(self.http, "GET", self.base + path).json()
            time.sleep(0.05)

    def cancel(self, query: RunningQuery, reason: str) -> None:
        """kill_query hands the reason to whoever waits for the result."""
        if not re.fullmatch(r"[0-9A-Za-z_]{1,64}", query.external_id):
            raise SourceError("The query ID is not valid", retry=False)
        text = reason.replace("'", "''")
        try:
            self._run(f"CALL system.runtime.kill_query(query_id => '{query.external_id}', message => '{text}')")
        except TrinoError as exc:
            if exc.name not in ("NOT_SUPPORTED", "INVALID_PROCEDURE_ARGUMENT"):  # those two: it is over already
                raise SourceError(f"Trino did not stop the query ({exc.name})", retry=exc.name != "PERMISSION_DENIED") from None
