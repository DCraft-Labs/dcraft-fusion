"""Amazon Redshift, provisioned and serverless, over its SQL port.

Sources, checked 2026-12-26 on docs.aws.amazon.com/redshift: SYS_QUERY_HISTORY, SYS_QUERY_DETAIL,
SYS_SERVERLESS_USAGE, PG_CANCEL_BACKEND, STV_SLICES, statement_timeout, "Billing for Amazon Redshift
Serverless". Only tested against tables of the same form in Postgres.

Redshift does not say what a query cost. A cluster is paid by the hour of each node, a serverless
workgroup by the RPU seconds it charged. Both are shared out over the queries that ended in the same
hour, by how long each one worked.
"""
from __future__ import annotations

import re
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Iterator, List, Optional, Tuple

import psycopg2

from app.services.platform.cost_client import (
    PAGE, WAIT_SECONDS, Client, OwnLimit, PastQuery, RunningQuery, SourceError, need, secret, whole,
)
from app.utils import addresses, db_tls
from app.utils.public_http import BlockedAddress

HOUR = 3600.0

# The bytes are those of the scan steps. A step_id below 0 marks the sums of a segment or stream.
_READ = """LEFT JOIN (SELECT query_id, SUM(input_bytes) AS bytes FROM sys_query_detail
  WHERE step_name = 'scan' AND step_id >= 0 AND start_time >= %(since)s GROUP BY query_id) d ON d.query_id = q.query_id"""

# User 1 is Redshift itself. The text ends after 4,000 characters.
_HISTORY = f"""
SELECT q.query_id, q.start_time, q.user_id, q.query_text, q.elapsed_time, d.bytes, q.execution_time, q.end_time,
       TRIM(q.status), TRIM(q.query_label), TRIM(q.database_name)
FROM sys_query_history q {_READ}
WHERE q.start_time >= %(since)s AND q.end_time IS NOT NULL AND q.user_id > 1
  AND TRIM(q.status) IN ('success', 'failed', 'canceled') AND TRIM(q.query_type) NOT IN ('UTILITY', 'COMMAND')
ORDER BY q.start_time, q.query_id
LIMIT {PAGE}"""

_WORKED = """
SELECT DATE_TRUNC('hour', end_time), SUM(execution_time) FROM sys_query_history
WHERE end_time >= %(since)s AND user_id > 1 GROUP BY 1"""

_CHARGED = """
SELECT DATE_TRUNC('hour', end_time), SUM(charged_seconds) FROM sys_serverless_usage
WHERE end_time >= %(since)s GROUP BY 1"""

_RUNNING = f"""
SELECT q.query_id, q.start_time, q.user_id, q.query_text, q.queue_time, d.bytes, q.session_id, TRIM(q.query_type),
       TRIM(q.database_name)
FROM sys_query_history q {_READ}
WHERE q.start_time >= %(since)s AND TRIM(q.status) IN ('running', 'returning') AND q.user_id > 1
  AND q.session_id <> pg_backend_pid()"""

_STILL = """
SELECT 1 FROM sys_query_history WHERE session_id = %(session)s AND query_id = %(query)s
  AND TRIM(status) IN ('running', 'returning')"""


def _utc(at: datetime) -> datetime:
    return at.replace(tzinfo=timezone.utc) if at.tzinfo is None else at.astimezone(timezone.utc)


def _bare(at: datetime) -> datetime:
    """Redshift's system views hold UTC without a time zone."""
    return at.astimezone(timezone.utc).replace(tzinfo=None)


def _hour(at: datetime) -> datetime:
    return at.replace(minute=0, second=0, microsecond=0)


class Redshift(Client):
    def __init__(self, config: Dict[str, Any], **_: Any):
        super().__init__(config)
        self.host = need(config, "host").removeprefix("https://").rstrip("/")
        self.place = self.host.split(".")[0][:255]
        self.port = int(config.get("port") or 5439)
        self._open: Optional[Any] = None
        self._timeout = "0"  # of the login, before we set our own

    def __exit__(self, *_: Any) -> None:
        super().__exit__()
        if self._open is not None:
            self._open.close()

    def _connect(self) -> Any:
        password = secret(self.config, "password")
        user, database = need(self.config, "username"), need(self.config, "database", "database_name")
        try:
            found = addresses.resolve(self.host, self.port)
        except BlockedAddress as exc:
            raise SourceError(str(exc), retry=str(exc) == addresses.NOT_FOUND) from None
        try:
            with db_tls.postgres(True, {"ssl_mode": "verify-full", "ssl_ca": self.config.get("ssl_ca")}) as tls:
                made = psycopg2.connect(host=",".join([self.host] * len(found)), hostaddr=",".join(found), port=self.port, dbname=database, user=user,
                                        password=password, connect_timeout=15, **tls)
        except psycopg2.Error as exc:
            refused = "authentication failed" in str(exc)
            # The message can name the user and the address, so it is not passed on.
            raise SourceError("The warehouse refused the login" if refused else
                              "Redshift could not be reached over an encrypted connection", retry=not refused) from None
        made.autocommit = True
        return made

    def _ask(self, sql: str, **values: Any) -> List[Tuple[Any, ...]]:
        try:
            if self._open is None:
                self._open = self._connect()
                with self._open.cursor() as cur:
                    cur.execute("SHOW statement_timeout")
                    self._timeout = cur.fetchone()[0]
                    cur.execute(f"SET statement_timeout TO {WAIT_SECONDS * 1000}")
            with self._open.cursor() as cur:
                cur.execute(sql, values)
                return cur.fetchall()
        except psycopg2.Error as exc:
            if exc.pgcode == "42501":
                raise SourceError("The login may not do this", retry=False) from None
            # The text of the error can quote a query.
            raise SourceError(f"Redshift did not answer the question ({exc.pgcode or type(exc).__name__})") from None

    def _users(self) -> Dict[int, str]:
        return {r[0]: r[1].strip().lower() for r in self._ask("SELECT usesysid, usename FROM pg_user")}

    def _nodes(self) -> int:
        """As many as there are now. The history of a cluster that was resized gets today's number."""
        return int(self._ask("SELECT COUNT(DISTINCT node) FROM stv_slices")[0][0])

    def _worked(self, since: datetime) -> Dict[datetime, float]:
        """Seconds of work of all queries together, by the hour in which they ended."""
        return {_utc(hour): float(us or 0) / 1e6 for hour, us in self._ask(_WORKED, since=_bare(_hour(since)))}

    def _shares(self, since: datetime) -> Any:
        """A function: how much of the cluster or workgroup a query used, in node hours or RPU hours."""
        worked, nodes = self._worked(since), self._nodes()

        def share(seconds: float, ended: datetime) -> Optional[float]:
            # Queries that together worked less than an hour leave the rest of it unused.
            everyone = worked.get(_hour(ended), 0.0)
            return seconds / HOUR * nodes / max(everyone / max(HOUR, seconds), 1.0) if nodes else None
        return share

    def history(self, since: datetime) -> Iterator[List[PastQuery]]:
        users, share = self._users(), self._shares(since)
        start = since
        while True:
            rows = self._ask(_HISTORY, since=_bare(start))
            page = [PastQuery(external_id=str(r[0]), started_at=_utc(r[1]), subject=users.get(r[2]), sql=(r[3] or "").strip(),
                              duration_ms=int((r[4] or 0) / 1000), bytes_scanned=whole(r[5]),
                              units=share(float(r[6] or 0) / 1e6, _utc(r[7])), failed=r[8] != "success",
                              tag=None if r[9] in (None, "", "default") else r[9][:255], place=self.place) for r in rows]
            if page:
                yield page
            if len(rows) < PAGE:
                return
            last = page[-1].started_at
            start = last if last > start else start + timedelta(microseconds=1)

    def _per_hour(self) -> Optional[float]:
        return float(self._nodes()) or None

    def running(self) -> List[RunningQuery]:
        now = datetime.now(timezone.utc)
        found = self._ask(_RUNNING, since=_bare(now - timedelta(days=2)))
        if not found:
            return []
        users, per_hour = self._users(), self._per_hour()
        return [RunningQuery(external_id=str(r[0]), started_at=_utc(r[1]), subject=users.get(r[2]), sql=(r[3] or "").strip(),
                             running_ms=max(int((now - _utc(r[1])).total_seconds() * 1000 - (r[4] or 0) / 1000), 0),
                             bytes_scanned=whole(r[5]), reads=r[7] == "SELECT", place=self.place, units_per_hour=per_hour,
                             address={"session": str(r[6])}) for r in found]

    def cancel(self, query: RunningQuery, reason: str) -> None:
        session = int(query.address["session"])
        # A session runs one query after the other, and only the session can be told to stop.
        if self._ask(_STILL, session=session, query=int(query.external_id)):
            self._ask("SELECT pg_cancel_backend(%(session)s)", session=session)

    def own_limits(self) -> List[OwnLimit]:
        self._ask("SELECT 1")
        found = re.fullmatch(r"(\d+) ?(ms|s|min|h|d)?", self._timeout.strip())
        if not found:
            return [OwnLimit("Longest time a query may run", None, "Redshift gave no readable answer.")]
        ms = int(found[1]) * {"s": 1000, "min": 60_000, "h": 3_600_000, "d": 86_400_000}.get(found[2] or "ms", 1)
        return [OwnLimit("Longest time a query may run", ms > 0,
                         f"{ms / 60_000:g} minutes for this login. Other users can have their own value." if ms else
                         "No limit for this login. Other users can have their own value.")]


class RedshiftServerless(Redshift):
    def _shares(self, since: datetime) -> Any:
        """Charges are written when a transaction ends, so the hour in which a query ended counts."""
        worked, charged = self._worked(since), {}
        try:
            charged = {_utc(hour): float(s or 0) for hour, s in self._ask(_CHARGED, since=_bare(_hour(since)))}
        except SourceError as exc:
            if exc.retry:
                raise
        if worked and not charged:
            self.notes.append("The cost is not known: only a superuser may read sys_serverless_usage.")

        def share(seconds: float, ended: datetime) -> Optional[float]:
            hour = _hour(ended)
            if not seconds:
                return 0.0
            return charged[hour] / HOUR * seconds / worked[hour] if charged.get(hour) and worked.get(hour) else None
        return share

    def _per_hour(self) -> Optional[float]:
        got = self._ask("SELECT compute_capacity FROM sys_serverless_usage WHERE compute_capacity > 0 ORDER BY end_time DESC LIMIT 1")
        return float(got[0][0]) if got else None
