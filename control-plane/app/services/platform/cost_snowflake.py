"""Snowflake over its SQL API.

Sources, checked 2026-12-25 on docs.snowflake.com: QUERY_HISTORY (view and table function),
QUERY_ATTRIBUTION_HISTORY, WAREHOUSE_METERING_HISTORY, SYSTEM$CANCEL_QUERY, SHOW WAREHOUSES,
"Overview of warehouses" for credits per hour.
"""
from __future__ import annotations

import base64
import hashlib
import re
import time
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Iterator, List, Optional

from app.services.platform.cost_client import (
    MAX_SQL, PAGE, WAIT_SECONDS, Client, OwnLimit, PastQuery, Place, PlaceHour, RunningQuery, SourceError, moment, need, number,
    pages, secret, send, whole,
)

# Credits come from QUERY_ATTRIBUTION_HISTORY, which leaves out idle warehouse time and can
# be up to eight hours late; until then a query has no cost.
_HISTORY = f"""
SELECT q.query_id, DATE_PART(epoch_millisecond, q.start_time), LOWER(q.user_name), LEFT(q.query_text, {MAX_SQL}),
       q.total_elapsed_time, q.bytes_scanned,
       a.credits_attributed_compute + COALESCE(a.credits_used_query_acceleration, 0),
       IFF(q.execution_status = 'SUCCESS', 'false', 'true'),
       LOWER(q.role_name), LEFT(q.query_tag, 255), q.warehouse_name, NULL
FROM snowflake.account_usage.query_history q
LEFT JOIN snowflake.account_usage.query_attribution_history a
  ON a.query_id = q.query_id AND a.start_time >= TO_TIMESTAMP_LTZ(?, 3)
WHERE q.start_time >= TO_TIMESTAMP_LTZ(?, 3) AND q.warehouse_name IS NOT NULL AND q.end_time IS NOT NULL
ORDER BY q.start_time, q.query_id
LIMIT {PAGE}"""

# Shows the queries of a warehouse to roles with MONITOR or OPERATE on it. Time in the queue
# costs nothing, so it is taken off.
_RUNNING = f"""
SELECT query_id, DATE_PART(epoch_millisecond, start_time), LOWER(user_name), LEFT(query_text, {MAX_SQL}),
       GREATEST(DATEDIFF('millisecond', start_time, CURRENT_TIMESTAMP()) - COALESCE(queued_overload_time, 0), 0),
       bytes_scanned, warehouse_name, warehouse_size, query_type
FROM TABLE(SNOWFLAKE.INFORMATION_SCHEMA.QUERY_HISTORY(RESULT_LIMIT => 10000))
WHERE UPPER(execution_status) = 'RUNNING' AND warehouse_name IS NOT NULL AND user_name <> CURRENT_USER()"""

# The part no query used, as Snowflake's documentation works it out. That column can be six hours late.
_HOURS = """
SELECT warehouse_name, DATE_PART(epoch_millisecond, start_time), SUM(credits_used_compute),
       SUM(credits_used_compute) - SUM(credits_attributed_compute_queries)
FROM snowflake.account_usage.warehouse_metering_history
WHERE start_time >= TO_TIMESTAMP_LTZ(?, 3) AND end_time <= DATEADD(hour, -6, CURRENT_TIMESTAMP()) AND warehouse_id > 0
GROUP BY 1, 2"""

# Standard warehouses of generation 1. Newer kinds cost more, so the figure is a lower limit for them.
CREDITS_PER_HOUR = {"XSMALL": 1, "SMALL": 2, "MEDIUM": 4, "LARGE": 8, "XLARGE": 16, "2XLARGE": 32, "3XLARGE": 64,
                    "4XLARGE": 128, "5XLARGE": 256, "6XLARGE": 512}


def credits_per_hour(size: Optional[str]) -> Optional[float]:
    return CREDITS_PER_HOUR.get(re.sub(r"[^0-9A-Z]", "", (size or "").upper()).replace("XXXLARGE", "3XLARGE")
                                .replace("XXLARGE", "2XLARGE"))


def _jwt(pem: str, account: str, user: str) -> str:
    from cryptography.hazmat.primitives import serialization
    from jose import jwt

    try:
        key = serialization.load_pem_private_key(pem.replace("\\n", "\n").encode(), password=None)
    except (TypeError, ValueError):
        raise SourceError("The private key could not be read; it must be PEM without a passphrase",
                          retry=False) from None
    public = key.public_key().public_bytes(serialization.Encoding.DER,
                                           serialization.PublicFormat.SubjectPublicKeyInfo)
    print_ = "SHA256:" + base64.b64encode(hashlib.sha256(public).digest()).decode()
    who = f"{account.split('.')[0].upper()}.{user.upper()}"
    private = key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                serialization.NoEncryption()).decode()
    now = int(time.time())
    return jwt.encode({"iss": f"{who}.{print_}", "sub": who, "iat": now, "exp": now + 3500}, private, "RS256")


class Snowflake(Client):
    def __init__(self, config: Dict[str, Any], **http: Any):
        account = need(config, "account", "host").lower().removeprefix("https://").removesuffix("/")
        self.account = account.removesuffix(".snowflakecomputing.com")
        if not re.fullmatch(r"[a-z0-9_.-]+", self.account):
            raise SourceError("The Snowflake account name is not valid", retry=False)
        self.base = f"https://{self.account.replace('_', '-')}.snowflakecomputing.com/api/v2/statements"
        self.body = {"timeout": WAIT_SECONDS, "warehouse": need(config, "warehouse")}
        if config.get("role"):
            self.body["role"] = config["role"]
        super().__init__(config, **http)

    def _headers(self) -> Dict[str, str]:
        token = secret(self.config, "access token or private key")
        kind = "PROGRAMMATIC_ACCESS_TOKEN"
        if "PRIVATE KEY" in token:
            token, kind = _jwt(token, self.account, need(self.config, "username")), "KEYPAIR_JWT"
        return {"Authorization": f"Bearer {token}", "X-Snowflake-Authorization-Token-Type": kind}

    def _ask(self, sql: str, *binds: int) -> Dict[str, Any]:
        """The first answer with the rows of all its parts."""
        headers = self._headers()
        bindings = {str(i): {"type": "FIXED", "value": str(v)} for i, v in enumerate(binds, 1)}
        res = send(self.http, "POST", self.base, headers=headers,
                   json={**self.body, "statement": sql, **({"bindings": bindings} if bindings else {})})
        handle = res.json().get("statementHandle")
        deadline = time.monotonic() + WAIT_SECONDS
        while res.status_code == 202:
            if time.monotonic() > deadline:
                raise SourceError("Snowflake took too long to answer")
            time.sleep(2)
            res = send(self.http, "GET", f"{self.base}/{handle}", headers=headers)
        got = res.json()
        got["data"] = list(got.get("data") or [])
        for part in range(1, len(got["resultSetMetaData"].get("partitionInfo") or [1])):
            got["data"] += send(self.http, "GET", f"{self.base}/{handle}", headers=headers,
                                params={"partition": part}).json()["data"]
        return got

    def _warehouses(self) -> List[Dict[str, Any]]:
        """SHOW runs without a warehouse, so asking costs nothing."""
        got = self._ask("SHOW WAREHOUSES")
        names = [c["name"].lower() for c in got["resultSetMetaData"]["rowType"]]
        return [dict(zip(names, row)) for row in got["data"]]

    def history(self, since: datetime) -> Iterator[List[PastQuery]]:
        return pages(lambda start: self._ask(_HISTORY, start, start)["data"], since)

    def running(self) -> List[RunningQuery]:
        # Reading the running queries can start the login's warehouse, which costs credits. So
        # that happens only while some warehouse has work.
        if not any(whole(w.get("running")) or whole(w.get("queued")) for w in self._warehouses()):
            return []
        return [RunningQuery(external_id=r[0], started_at=moment(r[1]), subject=r[2], sql=r[3] or "",
                             running_ms=whole(r[4]) or 0, bytes_scanned=whole(r[5]) or None, place=r[6],
                             units_per_hour=credits_per_hour(r[7]), reads=(r[8] or "").upper() == "SELECT")
                for r in self._ask(_RUNNING)["data"]]

    def cancel(self, query: RunningQuery, reason: str) -> None:
        if not re.fullmatch(r"[0-9A-Za-z-]{1,64}", query.external_id):
            raise SourceError("The query ID is not valid", retry=False)
        self._ask(f"SELECT SYSTEM$CANCEL_QUERY('{query.external_id}')")

    def places(self) -> List[Place]:
        # 0 and null both mean that it never suspends.
        return [Place(place=w["name"], name=w["name"], size=w.get("size"),
                      auto_stop_seconds=whole(w.get("auto_suspend")) or None) for w in self._warehouses()]

    def own_limits(self) -> List[OwnLimit]:
        """SHOW needs no running warehouse. Asks at most 20 warehouses for their timeout."""
        out = []
        for w in self._warehouses()[:20]:
            name = w["name"]
            monitor = w.get("resource_monitor")
            monitor = None if monitor in (None, "", "null") else monitor
            out.append(OwnLimit(f"{name}: credits", bool(monitor), f"Resource monitor {monitor}. Whether it suspends is set in the monitor."
                                if monitor else "No resource monitor on this warehouse. The account can have one."))
            quoted = '"' + name.replace('"', '""') + '"'
            try:
                got = self._ask(f"SHOW PARAMETERS LIKE 'STATEMENT_TIMEOUT_IN_SECONDS' IN WAREHOUSE {quoted}")
                row = dict(zip([c["name"].lower() for c in got["resultSetMetaData"]["rowType"]], got["data"][0]))
            except (SourceError, IndexError):
                out.append(OwnLimit(f"{name}: longest time", None, "The login may not see it."))
                continue
            seconds, changed = int(row["value"]), row["value"] != row.get("default")
            out.append(OwnLimit(f"{name}: longest time", changed, f"{seconds / 60:g} minutes" + ("." if changed else ", which is Snowflake's default.")))
        return out

    def hours(self, since: datetime) -> List[PlaceHour]:
        start = int(max(since, datetime.now(timezone.utc) - timedelta(days=364)).timestamp() * 1000)
        return [PlaceHour(place=r[0], hour=moment(r[1]), units=number(r[2]) or 0.0,
                          idle_units=None if r[3] is None else max(float(r[3]), 0.0))
                for r in self._ask(_HOURS, start)["data"]]
