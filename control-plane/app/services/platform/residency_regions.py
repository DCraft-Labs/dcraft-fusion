"""Finds out in which cloud region a system is, as far as its address and settings say it.

Only names that belong to a cloud provider count: anybody can call a server "eu-central-1.example.com".
What cannot be found stays empty, and a person types it.
"""
from __future__ import annotations

import re
import socket
from typing import Any, Dict, List, NamedTuple, Optional
from urllib.parse import urlsplit

import httpx

# Host names of cloud providers with the region in them. "R" stands for a region with a number,
# such as eu-central-1 or europe-west3, and "W" for one of Azure, such as westeurope.
_R = r"(?P<region>[a-z]+(?:-[a-z]+)*-?\d{1,2})"
_W = r"(?P<region>[a-z]+(?:-[a-z]+)*\d?)"
_HOSTS = [re.compile(re.sub(r"\b[RW]\b", lambda m: _R if m[0] == "R" else _W, p) + r"\Z") for p in (
    r"(?:.+\.)?s3[.-](?:dualstack\.)?R\.amazonaws\.com(?:\.cn)?",
    r"(?:.+\.)?R\.(?:[a-z0-9-]+\.)*amazonaws\.com(?:\.cn)?",
    r"(?:.+\.)?R\.on\.aws",
    r"R-[a-z]+\.googleapis\.com",
    r"(?:.+\.)?R\.rep\.googleapis\.com",
    r"(?:.+\.)?W\.cloudapp\.azure\.com",
    r"W\.api\.cognitive\.microsoft\.com",
    r"(?:.+\.)?R\.(?:oraclecloud|oci\.customer-oci)\.com",
    r"(?:.+\.)?R\.(?:aws|gcp)\.(?:clickhouse\.cloud|confluent\.cloud|neon\.tech|elastic-cloud\.com|cloud\.es\.io|found\.io)",
    r"(?:.+\.)?W\.azure\.(?:clickhouse\.cloud|confluent\.cloud|neon\.tech|elastic-cloud\.com|cloud\.es\.io|snowflakecomputing\.com)",
    r".+\.R\.(?:(?:aws|gcp|privatelink)\.)?snowflakecomputing\.com",
    r".+\.R-\d+\.(?:aws|gcp)\.cloud\.qdrant\.io",
    r".+\.W-\d+\.azure\.cloud\.qdrant\.io",
    r"(?:aws|gcp)-\d+-R\.pooler\.supabase\.com",
)]
_AWS = re.compile(r"(?:.+\.)?amazonaws\.com(?:\.cn)?\Z")
_BUCKET = re.compile(r"\A[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]\Z")


class Found(NamedTuple):
    region: str
    how: str  # in words, for the screen


def host_of(address: Any) -> str:
    text = str(address or "").strip().lower()
    if not text:
        return ""
    try:
        return (urlsplit(text if "://" in text else f"//{text}").hostname or "").rstrip(".")
    except ValueError:
        return ""


def from_host(host: str) -> Optional[str]:
    """The region in the name of a cloud provider's host."""
    host = host.lower().rstrip(".")
    for pattern in _HOSTS:
        m = pattern.match(host)
        if m and m["region"] not in ("s3", "ec2", "route53"):
            return m["region"]
    return None


def _alias(host: str) -> Optional[str]:
    """Many services give out a general name that points to a machine in one region."""
    try:
        name, others, _ = socket.gethostbyname_ex(host)
    except (OSError, UnicodeError):
        return None
    for candidate in [name, *others]:
        region = from_host(candidate)
        if region:
            return region
    return None


def _bucket(name: str) -> Optional[Found]:
    """AWS says where a bucket is to anybody who knows its name, also without a login."""
    if not _BUCKET.match(name):
        return None
    try:
        answer = httpx.head(f"https://s3.amazonaws.com/{name}", timeout=5.0, follow_redirects=False)
    except httpx.HTTPError:
        return None
    region = answer.headers.get("x-amz-bucket-region")
    return Found(region.lower(), "AWS says where the bucket is") if region and answer.status_code != 404 else None


def _own_s3(endpoint: Any) -> bool:
    host = host_of(endpoint)
    return bool(host) and not _AWS.match(host)


def find(kind: str, cfg: Dict[str, Any], online: bool = True) -> Optional[Found]:
    """Where a source or destination is. ``cfg`` holds its settings; secrets are not read."""
    kind = (kind or "").lower()
    if kind in ("kinesis", "motherduck"):
        own = host_of(cfg.get("endpoint"))  # an endpoint of its own says more than the region it is signed for
        typed = str(cfg.get("region") or "").strip().lower()
        return _named(own, online) if own else Found(typed, "the region in its settings") if typed else None
    warehouse = str(cfg.get("warehouse") or "")
    bucket = str(cfg.get("bucket") or "")
    if warehouse.startswith(("s3://", "s3a://")):
        bucket = bucket or urlsplit(warehouse).netloc
    s3 = bool(bucket) and (kind in ("iceberg", "s3") or cfg.get("storage") in ("s3", "S3") or warehouse.startswith("s3"))
    if s3:
        endpoint = cfg.get("s3_endpoint") or cfg.get("endpoint")
        if _own_s3(endpoint):
            return _named(host_of(endpoint), online)  # a region setting means nothing for MinIO
        typed = cfg.get("aws_region") or cfg.get("s3_region") or cfg.get("region")
        return (_bucket(bucket) if online else None) or (
            Found(str(typed).lower(), "the region in its settings") if typed else None)
    if kind == "bigquery":
        place = str(cfg.get("location") or "").strip().lower()
        return Found(place, "the location for new datasets in its settings") if place else None
    if kind == "snowflake":
        account = str(cfg.get("account") or cfg.get("host") or "").strip().lower().removesuffix(".snowflakecomputing.com")
        return _named(f"{account}.snowflakecomputing.com", online) if account else None
    if kind == "fabric":  # without it, the address is the one for the whole world
        place = str(cfg.get("region") or "").strip().lower()
        return Found(place, "the region in its settings, which is part of its address") if place else None
    if kind == "motherduck":  # its address is made from the region, and the bucket must be there too
        place = str(cfg.get("region") or "").strip().lower()
        return Found(place, "the region in its settings, which is part of its address") if place else None
    if kind == "pinecone":
        place = str(cfg.get("region") or "").strip().lower()
        return Found(place, "the region for a new index in its settings") if place else None
    for key in ("host", "url", "endpoint", "bootstrap_servers", "brokers", "catalog_uri", "nessie_uri"):
        for part in str(cfg.get(key) or "").split(","):
            host = host_of(part)
            found = _named(host, online) if host else None
            if found:
                return found
    if kind == "redshift":  # behind a name of its own
        place = str(cfg.get("region") or "").strip().lower()
        return Found(place, "the region in its settings") if place else None
    return None


def _named(host: str, online: bool) -> Optional[Found]:
    region = from_host(host)
    if region:
        return Found(region, "its address")
    region = _alias(host) if online else None
    return Found(region, "the machine its address points to") if region else None


def find_host(host: str, online: bool = True) -> Optional[Found]:
    return _named(host, online) if host else None


def differ(typed: Optional[str], found: Optional[str]) -> bool:
    def plain(name: str) -> str:
        return re.sub(r"^(aws|gcp|azure|oci)-", "", name.strip().lower().replace("_", "-"))

    return bool(typed and found) and plain(typed) != plain(found)


def both(typed: Optional[str], found: Optional[str]) -> List[str]:
    """The regions a rule must allow: when the two differ, nobody knows which one is right."""
    if differ(typed, found):
        return [str(typed), str(found)]
    return [r for r in [typed or found] if r]
