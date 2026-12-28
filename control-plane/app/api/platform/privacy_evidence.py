"""The evidence ledger outside our database: copies of its hash, an export, and signatures."""
from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Dict, Optional
from urllib.parse import urlsplit

from fastapi import APIRouter, Depends, HTTPException, Request, status
from fastapi.responses import PlainTextResponse, StreamingResponse
from pydantic import Field, SecretStr, field_validator
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled
from app.api.platform.privacy import QuietRoute, can_approve
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import SessionLocal, get_db
from app.schemas.platform import Strict
from app.services.platform import check_ledger, evidence, privacy_anchor, privacy_sign
from app.services.platform.privacy_models import EvidenceAnchor
from app.utils.crypto import encrypt_secret

router = APIRouter(dependencies=[Depends(module_enabled("privacy"))], route_class=QuietRoute)
public = APIRouter()  # no sign-in: whoever holds a certificate may check it
MOST_BYTES = 5_000_000


class AnchorIn(Strict):
    bucket: str = Field(pattern=r"^[A-Za-z0-9][A-Za-z0-9.\-_]{1,253}[A-Za-z0-9]$")
    prefix: str = Field("", max_length=512)
    region: Optional[str] = Field(None, max_length=60)
    endpoint: Optional[str] = Field(None, max_length=512)  # empty for Amazon S3
    access_key: Optional[str] = Field(None, max_length=255)  # empty: the sign-in of the server
    secret_key: Optional[SecretStr] = None  # left out: keep the one that is stored
    lock_days: int = Field(0, ge=0, le=36500)
    every_minutes: int = Field(60, ge=5, le=10080)
    enabled: bool = True

    @field_validator("endpoint")
    @classmethod
    def _address(cls, value: Optional[str]) -> Optional[str]:
        if not value:
            return None
        parts = urlsplit(value)
        if parts.scheme not in ("http", "https") or not parts.hostname or parts.username or parts.query:
            raise ValueError("not an address")
        return value


def _out(a: Optional[EvidenceAnchor]) -> Optional[Dict[str, Any]]:
    return a and {"bucket": a.bucket, "prefix": a.prefix, "region": a.region, "endpoint": a.endpoint, "access_key": a.access_key,
                  "has_secret": bool(a.secret_encrypted), "lock_days": a.lock_days, "every_minutes": a.every_minutes, "enabled": a.enabled,
                  "written_seq": a.written_seq, "written_at": a.written_at, "tried_at": a.tried_at, "error": a.error}


@router.get("/ledger-copy")
def get_anchor(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Optional[Dict[str, Any]]:
    return _out(privacy_anchor.of(db, user.bank_id))


def _leave_old_bucket(db: Session, a: EvidenceAnchor) -> None:
    """A new bucket starts without copies, so a ledger that does not fit the old ones must not move."""
    if a.written_seq and a.enabled:
        try:
            privacy_anchor.still_true(db, a)
        except privacy_anchor.Changed as exc:
            raise HTTPException(status.HTTP_409_CONFLICT, detail=f"The ledger does not match the copies in the bucket so far. {exc}")
        except (privacy_anchor.Failed, PermissionError):
            pass  # it cannot be read any more, which may be why another is chosen. The ledger notes the change
    a.written_seq = 0


@router.put("/ledger-copy")
def set_anchor(body: AnchorIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Saves the bucket only after a first copy was written to it."""
    a = privacy_anchor.of(db, user.bank_id) or EvidenceAnchor(bank_id=user.bank_id, written_seq=0)
    moved = (a.bucket, a.endpoint, a.access_key) != (body.bucket, body.endpoint, body.access_key)
    if (a.bucket, a.endpoint or None, a.prefix) != (body.bucket, body.endpoint, body.prefix):
        _leave_old_bucket(db, a)
    if body.secret_key is not None:
        a.secret_encrypted = encrypt_secret(body.secret_key.get_secret_value())
    elif moved and a.secret_encrypted:  # a stored key must not be sent to an address that somebody else enters
        if body.access_key:
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The bucket or its login changed. Enter the secret key again")
        a.secret_encrypted = None
    for name in ("bucket", "prefix", "region", "endpoint", "access_key", "lock_days", "every_minutes", "enabled"):
        setattr(a, name, getattr(body, name))
    db.add(a)
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="ledger_copy", subject=body.bucket,
                    body={"enabled": a.enabled, "every_minutes": a.every_minutes, "lock_days": a.lock_days})
    if a.enabled:
        try:
            if a.lock_days and not privacy_anchor.can_lock(a):
                raise privacy_anchor.Failed("This bucket cannot lock objects. Choose one with object lock, or set the days to 0")
            privacy_anchor.write(db, a)
        except privacy_anchor.Failed as exc:
            db.rollback()
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    db.commit()
    return _out(a)


@router.post("/ledger-copy/check")
def check_anchor(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    a = privacy_anchor.of(db, user.bank_id)
    if a is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="No bucket is set for copies of the ledger's hash")
    try:
        return privacy_anchor.compare(db, a)
    except privacy_anchor.Failed as exc:
        raise HTTPException(status.HTTP_502_BAD_GATEWAY, detail=str(exc))


@router.get("/ledger-export", dependencies=[Depends(require_permission("platform:write"))])
def export_ledger(user: CurrentUser = Depends(get_current_user)) -> StreamingResponse:
    def lines():
        with SessionLocal() as db:  # the request's own session is closed before the answer is sent
            yield from privacy_anchor.export(db, user.bank_id)

    return StreamingResponse(lines(), media_type="application/x-ndjson",
                             headers={"Content-Disposition": 'attachment; filename="evidence-ledger.jsonl"'})


@public.get("/ledger-check.py", response_class=PlainTextResponse)
def ledger_check_program() -> str:
    """A small program that checks an export or a certificate without our product."""
    return Path(check_ledger.__file__).read_text(encoding="utf-8")


@public.get("/signing-keys")
def signing_keys(db: Session = Depends(get_db)) -> Any:
    return privacy_sign.public_keys(db)


@public.post("/certificates/check")
async def check_certificate(request: Request, db: Session = Depends(get_db)) -> Dict[str, Any]:
    raw = b""
    async for part in request.stream():
        raw += part
        if len(raw) > MOST_BYTES:
            raise HTTPException(status.HTTP_413_REQUEST_ENTITY_TOO_LARGE, detail="The document is too large")
    try:
        document = json.loads(raw)
        if not isinstance(document, dict):
            raise ValueError
    except (ValueError, RecursionError):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="This is not a certificate in JSON") from None
    return privacy_sign.check(db, document)
