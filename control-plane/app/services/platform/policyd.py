"""The one client of the policy service. Rules and cost estimates are worked out there and
nowhere else."""
from __future__ import annotations

from typing import Any, Dict, List, Optional, Sequence
from uuid import UUID

import httpx

from app.config import settings

BATCH = 5000  # most questions policyd takes at once


class Unavailable(Exception):
    """The policy service gave no usable answer. The text is safe to show."""


def post(path: str, body: Dict[str, Any], timeout: float) -> Dict[str, Any]:
    if not settings.POLICYD_TOKEN:
        raise Unavailable("POLICYD_TOKEN is not set, so the policy service cannot be asked")
    if not settings.POLICYD_URL:
        raise Unavailable("POLICYD_URL is not set, so the policy service cannot be asked")
    try:
        res = httpx.post(settings.POLICYD_URL.rstrip("/") + path, json=body, timeout=timeout, verify=settings.POLICYD_CA_FILE or True,
                         headers={"Authorization": f"Bearer {settings.POLICYD_TOKEN}"})
    except httpx.HTTPError as exc:
        raise Unavailable("The policy service did not answer") from exc
    except OSError as exc:  # httpx reads the file before it connects
        raise Unavailable("POLICYD_CA_FILE cannot be read") from exc
    if res.status_code == 409:
        raise Unavailable("The policy service at POLICYD_URL belongs to another customer")
    if res.status_code == 503:
        raise Unavailable("The policy service has not loaded its rules yet")
    if res.status_code != 200:
        raise Unavailable(f"The policy service answered with status {res.status_code}")
    return res.json()


def _batch(path: str, bank_id: Optional[UUID], key: str, items: Sequence[Dict[str, Any]], **more: Any) -> List[Dict[str, Any]]:
    answers: List[Dict[str, Any]] = []
    for start in range(0, len(items), BATCH):
        part = list(items[start:start + BATCH])
        got = post(path, {"bank_id": str(bank_id) if bank_id else None, key: part, **more}, 30.0).get("answers") or []
        if len(got) != len(part):
            raise Unavailable("The policy service left questions unanswered")
        answers.extend(got)
    return answers


def ask(bank_id: Optional[UUID], questions: Sequence[Dict[str, Any]], *modules: str) -> List[Dict[str, Any]]:
    """Answer every question, in order, without recording anything."""
    return _batch("/v1/check/batch", bank_id, "questions", questions, modules=list(modules))


def may_copy(bank_id: Optional[UUID], copies: Sequence[Dict[str, Any]]) -> List[Dict[str, Any]]:
    """May each table be written to its places? Shape: ``Copy`` in platform-go/internal/residency."""
    return _batch("/v1/residency/places", bank_id, "copies", copies)


def countries(regions: Sequence[str]) -> Dict[str, str]:
    return post("/v1/residency/countries", {"regions": sorted(set(regions))}, 10.0).get("countries") or {}


def allowed(patterns: Sequence[str], regions: Sequence[str]) -> Dict[str, bool]:
    """Which of the regions the patterns of a rule allow, such as "eu-*", "country:in" or "area:eea"."""
    got = post("/v1/residency/allowed", {"patterns": list(patterns), "regions": sorted(set(regions))}, 10.0).get("allowed") or {}
    return {region: got.get(region) is True for region in regions}
