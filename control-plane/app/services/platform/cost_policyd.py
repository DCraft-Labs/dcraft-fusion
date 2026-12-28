"""Asks policyd about SQL. The estimator lives there, so there is only one."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from app.services.platform.policyd import Unavailable, post

__all__ = ["Unavailable", "analyze", "estimate"]
BATCH_QUERIES = 500
BATCH_BYTES = 8 << 20


def _bank(bank_id: Optional[UUID]) -> str:
    return str(bank_id) if bank_id else ""


def estimate(bank_id: Optional[UUID], engine: str, sql: str) -> Dict[str, Any]:
    return post("/v1/cost/estimate", {"bank_id": _bank(bank_id), "engine": engine, "sql": sql}, 10.0)


def analyze(bank_id: Optional[UUID], engine: str, queries: List[str]) -> List[Dict[str, Any]]:
    """Shape without literals, fingerprints and tables of each query, in order."""
    out: List[Dict[str, Any]] = []
    batch: List[str] = []
    size = 0

    def send() -> None:
        nonlocal size
        if batch:
            got = post("/v1/cost/analyze", {"bank_id": _bank(bank_id), "engine": engine, "queries": batch}, 60.0)
            if len(got["queries"]) != len(batch):
                raise Unavailable("The policy service left queries unanswered")
            out.extend(got["queries"])
            batch.clear()
            size = 0

    for sql in queries:
        if len(batch) >= BATCH_QUERIES or size + 4 * len(sql) > BATCH_BYTES:
            send()
        batch.append(sql)
        size += 4 * len(sql)
    send()
    return out
