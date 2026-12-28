"""The signed webhook "erase this person" for systems we have nothing ready-made for.

We send, signed with the secret of the place (HMAC-SHA256 of ``<X-Timestamp>.<body>``, hex, in ``X-Signature: sha256=…``):

  {"answer_id", "erase_by", "person", "reference", "request_id", "type": "erase_person"}

The body is JSON with sorted names and no spaces. The answer is ``{"status": "erased" | "not_found" | "accepted" | "failed",
"proof": "…", "text": "…"}``. After ``accepted`` the system calls ``POST /api/v1/public/erasure-answers/<answer_id>`` with the
same JSON, signed in the same way. A plain 200 counts as ``accepted``, never as done.
"""
from __future__ import annotations

import hashlib
import hmac
import json
import re
from datetime import timedelta
from typing import Any, Dict, Optional

import httpx
from cryptography.fernet import InvalidToken
from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest
from app.services.platform import privacy, privacy_outside
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace, RequestFacts
from app.services.platform.privacy_requests import signature
from app.utils import public_http
from app.utils.crypto import decrypt_secret

ANSWERS = ("erased", "not_found", "accepted", "failed")
MOST_PROOF = 2000
FRESH = 300  # seconds a signature is good for


def canonical(body: Dict[str, Any]) -> bytes:
    return json.dumps(body, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")


def login(place: PrivacyPlace) -> Dict[str, Any]:
    return json.loads(decrypt_secret(place.login_encrypted)) if place.login_encrypted else {}


def signed_well(place: PrivacyPlace, stamp: str, given: str, body: bytes) -> bool:
    if not stamp.isdigit() or abs(privacy.now().timestamp() - int(stamp)) > FRESH:
        return False
    wanted = signature(login(place).get("secret", ""), stamp, body.decode("utf-8", "replace"))
    return hmac.compare_digest(f"sha256={wanted}".encode(), given.encode())


def step(db: Session, req: ErasureRequest, row: PrivacyConfirmation) -> None:
    if row.state == "waiting":  # it has accepted and did not answer yet; a reminder once a day
        row.state = "send"
    if row.state != "send":
        return
    place, facts, at = db.get(PrivacyPlace, row.privacy_place_id), db.get(RequestFacts, req.erasure_request_id), privacy.now()
    try:
        body = {"type": "erase_person", "answer_id": str(row.privacy_confirmation_id), "request_id": str(req.erasure_request_id), "reference": facts.external_ref,
                "person": decrypt_secret(facts.person_for_places), "erase_by": row.due_at.isoformat()}
        secret, stamp = login(place)["secret"], str(int(at.timestamp()))
        code, text = public_http.send_json(place.setup["url"], body, timeout=10.0, headers={
            "X-Timestamp": stamp, "X-Signature": f"sha256={signature(secret, stamp, canonical(body).decode())}"})
    except public_http.BlockedAddress as exc:
        privacy_outside._stuck(db, req, row, str(exc), "send")
        return
    except httpx.HTTPError as exc:
        _again(db, req, row, f"It did not answer ({type(exc).__name__})")
        return
    except (InvalidToken, TypeError, KeyError):
        privacy_outside._stuck(db, req, row, "The secret of this place or the person's value can no longer be decrypted", None)
        return
    if not 200 <= code < 300:
        _again(db, req, row, f"It answered with status {code}")
        return
    row.facts = {**row.facts, "tries": 0, "sent_at": at.isoformat()}
    try:
        said = json.loads(text)
        said = said if isinstance(said, dict) and said.get("status") in ANSWERS else {"status": "accepted"}
    except ValueError:
        said = {"status": "accepted"}
    answer(db, req, row, said)


def _again(db: Session, req: ErasureRequest, row: PrivacyConfirmation, why: str) -> None:
    tries = row.facts.get("tries", 0) + 1
    row.facts = {**row.facts, "tries": tries}
    if tries % 6 == 0:
        privacy_outside._stuck(db, req, row, why, "send")
        return
    row.error, row.next_at = why, privacy.now() + timedelta(minutes=2 ** (tries % 6))


def _safe(req: ErasureRequest, value: Any) -> Optional[str]:
    """A proof is kept for years, so it must not name the person."""
    text = value if isinstance(value, str) else json.dumps(value, ensure_ascii=False) if value is not None else None
    if not text:
        return None
    words = {text, *re.split(r"[\s\"'{}\[\](),;<>=]+", text), *re.split(r"[\s\"'{}\[\](),;<>=:]+", text)}
    if any(privacy.is_person(w, req.person_hash) for w in words if w):
        return "(left out, because it names the person)"
    return text[:MOST_PROOF]


def answer(db: Session, req: ErasureRequest, row: PrivacyConfirmation, said: Dict[str, Any]) -> None:
    """What the system says. Joins the caller's transaction."""
    status, text = said["status"], _safe(req, said.get("text"))
    if status == "accepted":
        if row.state != "waiting":
            privacy_outside._record(db, req, "place_accepted", row)
        row.state, row.error, row.next_at = "waiting", None, privacy.now() + timedelta(days=1)
        return
    if status == "failed":
        privacy_outside._stuck(db, req, row, text or "The system said that it failed", "send")
        return
    raw = said.get("proof")
    proof = {"text": _safe(req, raw), "sha256": hashlib.sha256(canonical({"proof": raw})).hexdigest()} if raw else None
    if status == "erased" and proof is None:
        privacy_outside._stuck(db, req, row, "The system said that the person is erased, but sent no proof", "send")
        return
    privacy_outside.done(db, req, row, "removed" if status == "erased" else "not_there", proof=proof, said=text)
