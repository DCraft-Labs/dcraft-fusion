"""Reads the charges for moving data out of the bill that a cloud exports.

AWS: a CUR 2.0 or FOCUS 1.0 export in S3. Azure: a FOCUS export in a storage container. Both as CSV, plain
or gzip. Google: the detailed usage cost table in BigQuery. Everything else on the bill is skipped here.

Sources, checked 2026-12-26: AWS Data Exports (delivery, manifest, table dictionaries, "Understanding your data
transfer charges"), Azure exports tutorial, FOCUS schema, List Blobs and the retail price list, Google "Export Cloud
Billing data to BigQuery". The names of Google's transfer SKUs and the form of tags in AWS's CSV are not documented there.
"""
from __future__ import annotations

import csv
import gzip
import io
import json
import logging
import re
import time
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import date, datetime, timezone
from typing import Any, Dict, Iterable, Iterator, List, Optional, Tuple
from urllib.parse import quote, urlsplit
from xml.etree import ElementTree

import httpx

from app.services.platform.cost_bigquery import BigQuery
from app.services.platform.cost_client import SourceError, need, number, secret
from app.utils import addresses

CLOUDS = ("aws", "azure", "gcp")
LONGEST = 45 * 60  # seconds for one bill
# httpx writes every address to the log, and a shared access signature is part of the address.
logging.getLogger("httpx").setLevel(logging.WARNING)


@dataclass(frozen=True)
class Charge:
    day: date
    kind: str
    route: str
    service: str
    resource: str
    tag: str
    gb: Optional[float]
    amount: float
    currency: str


# ---------------------------------------------------------------- what a charge is for

_AWS = [(re.compile(p), kind) for p, kind in (
    (r"(?:^|-)DataTransfer-Regional-Bytes$", "zones"),
    (r"(?:^|-)AWS-(?:Out|In)-Bytes", "regions"),
    (r"(?:^|-)DataTransfer-(?:Out|In)-Bytes$", "internet"),
    (r"(?:^|-)(?:NatGateway|TransitGateway|VpcEndpoint)-(?:Prvd-)?Bytes$", "gateway"),
    (r"DataTransfer|DataXfer", "other"))]
# Azure's meters and Google's SKUs are written out in words.
_WORDS = [(re.compile(p, re.I), kind) for p, kind in (
    (r"inter[- ](?:availability )?zone", "zones"),
    (r"inter[- ]region|inter[- ]?continent|global.*peering", "regions"),
    (r"nat.*data process|nat gateway.*data|private link.*data process", "gateway"),
    (r"internet.*(?:data transfer|egress)|(?:data transfer|egress).*internet|^bandwidth.*data transfer (?:out|in)", "internet"),
    (r"data transfer|egress|vnet peering|virtual network.*peering", "other"))]


def aws_kind(usage: str) -> Optional[str]:
    return next((kind for pattern, kind in _AWS if pattern.search(usage)), None)


def words_kind(text: str) -> Optional[str]:
    return next((kind for pattern, kind in _WORDS if pattern.search(text)), None)


def aws_route(usage: str) -> str:
    found = re.match(r"([A-Z0-9]+)-([A-Z0-9]+)-AWS-(Out|In)-Bytes", usage)
    if not found:
        return ""
    here, there = found[1], found[2]
    return f"{here} to {there}" if found[3] == "Out" else f"{there} to {here}"


# ---------------------------------------------------------------- files

def _plain(name: str) -> str:
    """AWS writes "user:Team" as user_team, depending on the export."""
    return re.sub(r"[^a-z0-9]+", "_", re.sub(r"^user[:_]", "", name.strip().lower())).strip("_")


def _tag(text: str, name: str) -> str:
    if not text or not text.startswith("{"):
        return ""
    try:
        found = json.loads(text)
        return next((str(v)[:255] for k, v in found.items() if _plain(k) == _plain(name) and v), "")
    except (ValueError, AttributeError):
        return ""


def _day(text: str) -> date:
    return datetime.fromisoformat(text.strip().replace("Z", "+00:00")[:10]).date()


def _gb(quantity: Any, unit: str) -> Optional[float]:
    return number(quantity) if re.fullmatch(r"(?:1 )?(?:GB|GiB|Gigabytes?)", (unit or "").strip(), re.I) else None


def charges(lines: Iterable[str], cloud: str, tag: str) -> Iterator[Charge]:
    """The transfer charges in one CSV file."""
    rows = csv.DictReader(lines)
    names = set(rows.fieldnames or [])
    if not names:
        return  # AWS overwrites files that are no longer needed with empty ones
    if "line_item_usage_type" in names:
        read = _cur
    elif cloud == "aws" and "x_UsageType" in names:
        read = _focus_aws
    elif cloud == "azure" and "x_SkuMeterCategory" in names:
        read = _focus_azure
    elif cloud == "aws":
        raise SourceError("The export does not say what kind of usage a line is. Choose CUR 2.0 or FOCUS 1.0; FOCUS 1.2 leaves it out", retry=False)
    else:
        raise SourceError("This is not a FOCUS export of Azure: the column x_SkuMeterCategory is missing", retry=False)
    for row in rows:
        found = read(row, tag)
        if found is not None and (found.amount or found.gb):
            yield found


def _cur(r: Dict[str, str], tag: str) -> Optional[Charge]:
    usage = r["line_item_usage_type"] or ""
    kind = aws_kind(usage)
    if kind is None or r.get("line_item_line_item_type") not in ("Usage", "DiscountedUsage", None):
        return None
    return Charge(_day(r["line_item_usage_start_date"]), kind, aws_route(usage), r.get("line_item_product_code") or "",
                  r.get("line_item_resource_id") or "", _tag(r.get("resource_tags") or r.get("tags") or "", tag),
                  _gb(r.get("line_item_usage_amount"), r.get("pricing_unit") or ""),
                  number(r.get("line_item_unblended_cost")) or 0.0, r.get("line_item_currency_code") or "USD")


def _focus(r: Dict[str, str], tag: str, kind: str, route: str) -> Charge:
    return Charge(_day(r["ChargePeriodStart"]), kind, route, r.get("ServiceName") or "", r.get("ResourceId") or "",
                  _tag(r.get("Tags") or "", tag), _gb(r.get("ConsumedQuantity"), r.get("ConsumedUnit") or ""),
                  number(r.get("BilledCost")) or 0.0, r.get("BillingCurrency") or "USD")


def _focus_aws(r: Dict[str, str], tag: str) -> Optional[Charge]:
    usage = r["x_UsageType"] or ""
    kind = aws_kind(usage)
    return _focus(r, tag, kind, aws_route(usage)) if kind and r.get("ChargeCategory") == "Usage" else None


def _focus_azure(r: Dict[str, str], tag: str) -> Optional[Charge]:
    meter = " ".join(r.get(c) or "" for c in ("x_SkuMeterCategory", "x_SkuMeterSubcategory", "x_SkuMeterName", "SkuMeter"))
    kind = words_kind(meter)
    return _focus(r, tag, kind, r.get("RegionName") or "") if kind and r.get("ChargeCategory") == "Usage" else None


class _Chunks(io.RawIOBase):
    """Reads what arrives in pieces as one file, and stops when it takes too long."""

    def __init__(self, chunks: Iterable[bytes], until: float):
        self.chunks, self.rest, self.until = iter(chunks), b"", until

    def readable(self) -> bool:
        return True

    def readinto(self, into: Any) -> int:
        if time.monotonic() > self.until:
            raise SourceError("Reading the bill took too long", retry=False)
        while not self.rest:
            piece = next(self.chunks, None)
            if piece is None:
                return 0
            self.rest = piece
        n = min(len(into), len(self.rest))
        into[:n], self.rest = self.rest[:n], self.rest[n:]
        return n


def lines(chunks: Iterable[bytes], until: float) -> Iterator[str]:
    raw = io.BufferedReader(_Chunks(chunks, until), 1 << 20)
    data = gzip.GzipFile(fileobj=raw) if raw.peek(2)[:2] == b"\x1f\x8b" else raw
    return io.TextIOWrapper(data, encoding="utf-8-sig", newline="")


def _csv_only(name: str) -> str:
    if not re.search(r"\.csv(\.gz)?$", name, re.I):
        raise SourceError("The export must be CSV, plain or gzip. Parquet is not read", retry=False)
    return name


# ---------------------------------------------------------------- where the bills are

def read(cloud: str, config: Dict[str, Any], tag: str, months: List[date]) -> Iterator[Tuple[date, Iterator[Charge]]]:
    """For each month that has a bill: its first day, and its transfer charges."""
    until = time.monotonic() + LONGEST
    return {"aws": _aws, "azure": _azure, "gcp": _google}[cloud](config, tag, months, until)


def _aws(config: Dict[str, Any], tag: str, months: List[date], until: float) -> Iterator[Tuple[date, Iterator[Charge]]]:
    bucket, folder = need(config, "bucket"), f"{str(config.get('prefix') or '').strip('/')}/{need(config, 'export')}".strip("/")
    s3 = addresses.aws_client("s3", region_name=need(config, "region"), aws_access_key_id=need(config, "username"),
                              aws_secret_access_key=secret(config, "secret access key"))
    with _aws_errors():
        for month in months:
            at = f"{folder}/metadata/BILLING_PERIOD={month:%Y-%m}/"
            found = s3.list_objects_v2(Bucket=bucket, Prefix=at, Delimiter="/").get("Contents") or []
            key = next((o["Key"] for o in found if o["Key"].endswith("Manifest.json")), None)
            if key is None:
                continue
            files = json.loads(s3.get_object(Bucket=bucket, Key=key)["Body"].read(10 << 20)).get("dataFiles") or []
            yield month, _aws_files(s3, bucket, folder, files, tag, until)


def _aws_files(s3: Any, bucket: str, folder: str, files: List[str], tag: str, until: float) -> Iterator[Charge]:
    for file in files:
        if not file.startswith(f"s3://{bucket}/{folder}/"):  # the list is only data
            raise SourceError("The list of files of the export names a place outside of the export", retry=False)
        key = _csv_only(file.split("/", 3)[3])
        with _aws_errors():
            yield from charges(lines(s3.get_object(Bucket=bucket, Key=key)["Body"].iter_chunks(1 << 20), until), "aws", tag)


@contextmanager
def _aws_errors() -> Iterator[None]:
    from botocore.exceptions import BotoCoreError, ClientError

    try:
        yield
    except ClientError as exc:
        code = str(exc.response.get("Error", {}).get("Code") or "unknown")
        status = exc.response.get("ResponseMetadata", {}).get("HTTPStatusCode") or 500
        raise SourceError(f"S3 refused to read the export ({code})", retry=status >= 500) from None
    except (BotoCoreError, addresses.BlockedAddress) as exc:
        raise SourceError(f"S3 did not answer ({type(exc).__name__})") from None


AZURE_HOST = re.compile(r"[a-z0-9]{3,24}\.blob\.core\.(?:windows\.net|chinacloudapi\.cn|usgovcloudapi\.net)")


def check_container(url: str) -> str:
    """Only a container of Azure, because the signature goes with every call."""
    at = urlsplit(url.strip().rstrip("/"))
    if at.scheme != "https" or not AZURE_HOST.fullmatch(at.netloc) or not re.fullmatch(r"/[a-z0-9$-]{3,63}", at.path) or at.query or at.fragment:
        raise ValueError("The container must look like https://account.blob.core.windows.net/container, without the signature")
    return url.strip().rstrip("/")


def _azure(config: Dict[str, Any], tag: str, months: List[date], until: float) -> Iterator[Tuple[date, Iterator[Charge]]]:
    container, signature = check_container(need(config, "container")), secret(config, "shared access signature").lstrip("?")
    folder = f"{str(config.get('prefix') or '').strip('/')}/{need(config, 'export')}".strip("/") + "/"
    with httpx.Client(timeout=60.0) as http:
        names, marker = [], ""
        while True:
            page = ElementTree.fromstring(_blob(http, f"{container}?restype=container&comp=list&prefix={quote(folder, safe='')}"
                                                      f"&marker={quote(marker, safe='')}&{signature}"))
            names += [b.text for b in page.iterfind("./Blobs/Blob/Name") if b.text and b.text.endswith("/manifest.json")]
            marker = page.findtext("NextMarker") or ""
            if not marker:
                break
        for month in months:
            newest: Tuple[str, List[Dict[str, Any]]] = ("", [])
            for name in names:
                if re.search(rf"/{month:%Y%m}01-\d{{8}}/", name):
                    found = json.loads(_blob(http, f"{container}/{quote(name)}?{signature}"))
                    newest = max(newest, (str((found.get("runInfo") or {}).get("submittedTime") or "0"), found.get("blobs") or []), key=lambda n: n[0])
            if newest[0]:
                yield month, _azure_files(http, container, folder, signature, newest[1], tag, until)


def _azure_files(http: httpx.Client, container: str, folder: str, signature: str, blobs: List[Dict[str, Any]], tag: str,
                 until: float) -> Iterator[Charge]:
    for blob in blobs:
        name = _csv_only(str(blob.get("blobName") or "").strip().lstrip("/"))
        if not name.startswith(folder):
            raise SourceError("The list of files of the export names a place outside of the export", retry=False)
        with _blob_errors(), http.stream("GET", f"{container}/{quote(name)}?{signature}") as res:
            _check(res)
            yield from charges(lines(res.iter_raw(1 << 20), until), "azure", tag)


def _blob(http: httpx.Client, url: str) -> bytes:
    with _blob_errors():
        res = http.get(url)
        _check(res)
        return res.content


def _check(res: httpx.Response) -> None:
    if res.status_code != 200:
        retry = res.status_code == 429 or res.status_code >= 500
        raise SourceError(f"The storage account answered with status {res.status_code}" + (
            "" if retry else ". Check that the signature is still valid and allows Read and List"), retry=retry)


@contextmanager
def _blob_errors() -> Iterator[None]:
    try:
        yield
    except httpx.HTTPError as exc:  # its text holds the address with the signature
        raise SourceError(f"The storage account did not answer ({type(exc).__name__})") from None


_GOOGLE = """
SELECT CAST(DATE(usage_start_time) AS STRING), sku.description, service.description, resource.name, location.region,
       (SELECT ANY_VALUE(l.value) FROM UNNEST(labels) AS l WHERE l.key = '{tag}'), currency,
       SUM(cost + IFNULL((SELECT SUM(c.amount) FROM UNNEST(credits) AS c), 0)),
       SUM(IF(usage.unit = 'bytes', usage.amount, NULL)) / 1e9
FROM `{table}`
WHERE usage_start_time >= TIMESTAMP_MILLIS(@since) AND cost_type = 'regular'
  AND REGEXP_CONTAINS(LOWER(sku.description), r'data transfer|egress|nat data processing')
GROUP BY 1, 2, 3, 4, 5, 6, 7"""
TABLE = re.compile(r"[a-z0-9.:-]+\.[A-Za-z0-9_]+\.gcp_billing_export_resource_v1_[A-Za-z0-9_]+")
LABEL = re.compile(r"[a-z][a-z0-9_-]{0,62}")


def _google(config: Dict[str, Any], tag: str, months: List[date], until: float) -> Iterator[Tuple[date, Iterator[Charge]]]:
    table = need(config, "table")
    if not TABLE.fullmatch(table) or not LABEL.fullmatch(tag):
        raise SourceError("The name of the table or of the label is not valid", retry=False)
    since = datetime(months[-1].year, months[-1].month, 1, tzinfo=timezone.utc)
    with BigQuery(config) as client:
        rows = client._ask(_GOOGLE.format(table=table, tag=tag), int(since.timestamp() * 1000))
    found = [Charge(date.fromisoformat(r[0]), kind, _google_route(r[1], r[4] or ""), r[2] or "", r[3] or "", r[5] or "",
                    number(r[8]), number(r[7]) or 0.0, r[6] or "USD") for r in rows if (kind := words_kind(r[1] or ""))]
    for month in months:
        yield month, iter([c for c in found if (c.day.year, c.day.month) == (month.year, month.month)])


def _google_route(sku: str, region: str) -> str:
    found = re.search(r"\bfrom (.+? to .+)$", sku)
    return (found[1] if found else region)[:255]
