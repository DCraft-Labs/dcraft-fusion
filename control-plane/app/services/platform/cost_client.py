"""What the warehouse clients have in common: ``cost_snowflake``, ``cost_databricks``,
``cost_bigquery``, ``cost_redshift`` and ``cost_trino``.

SQL text that comes from a warehouse can hold personal data: it goes to policyd to have its
literals removed, and is never stored or logged.
"""
from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, Callable, Dict, Iterator, List, Optional

import httpx

from app.utils.crypto import decrypt_secret

PAGE = 2000
MAX_SQL = 20_000  # characters; a longer query is cut, and then cannot be read completely
WAIT_SECONDS = 300


class SourceError(Exception):
    """The warehouse refused or failed. ``retry`` is False when only a person can fix it."""

    def __init__(self, message: str, retry: bool = True):
        super().__init__(message)
        self.retry = retry


@dataclass
class PastQuery:
    external_id: str
    started_at: datetime
    subject: Optional[str]
    sql: str
    duration_ms: Optional[int]
    bytes_scanned: Optional[int]
    units: Optional[float]  # credits, DBUs or slot hours
    failed: bool
    role: Optional[str] = None
    tag: Optional[str] = None
    place: Optional[str] = None
    bytes_billed: Optional[int] = None


@dataclass
class RunningQuery:
    external_id: str
    started_at: datetime
    running_ms: int
    subject: Optional[str]
    sql: str
    reads: bool  # it only reads: stopping it leaves nothing half done
    place: Optional[str] = None
    bytes_scanned: Optional[int] = None
    units: Optional[float] = None  # used so far, where the warehouse says so
    units_per_hour: Optional[float] = None  # of the whole warehouse it runs on
    address: Dict[str, str] = field(default_factory=dict)  # what else is needed to stop it


@dataclass
class Place:
    """A warehouse. ``auto_stop_seconds`` is None when it never stops by itself."""

    place: str
    name: str
    size: Optional[str]
    auto_stop_seconds: Optional[int]


@dataclass
class PlaceHour:
    place: str
    hour: datetime
    units: float
    idle_units: Optional[float]


@dataclass
class OwnLimit:
    """A limit that the warehouse enforces itself. ``on`` is None when the login may not see it."""

    title: str
    on: Optional[bool]
    detail: str


class Client:
    """One warehouse login. ``limits_cost`` says whether the cost of a running query can be told."""

    def __init__(self, config: Dict[str, Any], **http: Any):
        self.config = config
        self.notes: List[str] = []  # what an import could not find out, for its result
        self.http = httpx.Client(timeout=60.0, **http)

    def __enter__(self) -> "Client":
        return self

    def __exit__(self, *_: Any) -> None:
        self.http.close()

    def history(self, since: datetime) -> Iterator[List[PastQuery]]:
        raise NotImplementedError

    def running(self) -> List[RunningQuery]:
        raise NotImplementedError

    def cancel(self, query: RunningQuery, reason: str) -> None:
        """Ask the warehouse to stop a query. Whether it did is seen at the next look."""
        raise NotImplementedError

    def places(self) -> List[Place]:
        return []

    def hours(self, since: datetime) -> List[PlaceHour]:
        return []

    def own_limits(self) -> List[OwnLimit]:
        """Which limits the warehouse has in force now. Reads only."""
        return []


def need(config: Dict[str, Any], *names: str) -> str:
    for name in names:
        if config.get(name):
            return str(config[name]).strip()
    raise SourceError(f"The login has no {names[0]}", retry=False)


def secret(config: Dict[str, Any], what: str) -> str:
    if not config.get("password_encrypted"):
        raise SourceError(f"The login has no {what} in its password field", retry=False)
    try:
        return decrypt_secret(config["password_encrypted"]).strip()
    except Exception:  # noqa: BLE001 - the cause could contain the secret
        raise SourceError("The stored secret could not be decrypted", retry=False) from None


def send(client: httpx.Client, method: str, url: str, **kw: Any) -> httpx.Response:
    try:
        res = client.request(method, url, **kw)
    except httpx.HTTPError as exc:
        raise SourceError(f"The warehouse did not answer ({type(exc).__name__})") from None
    if res.status_code in (401, 403):
        raise SourceError("The warehouse refused the login, or the login may not do this", retry=False)
    if res.status_code >= 400:
        # The body can quote the query, so only the status is kept.
        raise SourceError(f"The warehouse answered with status {res.status_code}",
                          retry=res.status_code == 429 or res.status_code >= 500)
    return res


def whole(value: Any) -> Optional[int]:
    return None if value in (None, "") else int(float(value))


def number(value: Any) -> Optional[float]:
    return None if value in (None, "") else float(value)


def moment(ms: Any) -> datetime:
    return datetime.fromtimestamp(int(float(ms)) / 1000, timezone.utc)


def yes(value: Any) -> bool:
    return str(value).lower() in ("true", "1")


def pages(run: Callable[[int], List[List[Any]]], since: datetime) -> Iterator[List[PastQuery]]:
    """Walk forward in time. The last moment of a page is read again, because a page can end
    in the middle of it; storing a query twice changes nothing.

    Columns: id, start in ms, user, text, duration in ms, bytes, units, failed, role, tag, place, bytes billed.
    """
    start = int(since.timestamp() * 1000)
    while True:
        rows = run(start)
        page = [PastQuery(external_id=str(r[0]), started_at=moment(r[1]), subject=r[2], sql=r[3] or "",
                          duration_ms=whole(r[4]), bytes_scanned=whole(r[5]), units=number(r[6]), failed=yes(r[7]),
                          role=r[8], tag=r[9], place=r[10], bytes_billed=whole(r[11])) for r in rows]
        if page:
            yield page
        if len(rows) < PAGE:
            return
        last = int(float(rows[-1][1]))
        start = last if last > start else start + 1
