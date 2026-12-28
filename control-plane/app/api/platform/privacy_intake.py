"""Erasure requests that come as a file or from a system outside, and the law that sets their deadline."""
from __future__ import annotations

import json
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Request, Response, status
from pydantic import Field, SecretStr
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped
from app.api.platform.privacy import QuietRoute, can_approve, can_request
from app.auth.dependencies import CurrentUser, get_current_user
from app.database import get_db
from app.models.platform import ErasureRequest, ModuleSetting
from app.schemas.platform import Strict
from app.services.platform import evidence, privacy, privacy_erasure, privacy_laws, privacy_requests
from app.services.platform.privacy_models import PrivacyIntake, RequestFacts
from app.utils import public_http
from app.utils.crypto import encrypt_secret

router = APIRouter(dependencies=[Depends(module_enabled("privacy"))], route_class=QuietRoute)
public = APIRouter(route_class=QuietRoute)  # signed in by the token of an intake
MOST_BODY = 20_000


# ── Laws ────────────────────────────────────────────────────────────────────
@router.get("/laws")
def laws(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    options = privacy_requests.raw_options(db, user.bank_id)
    return {"laws": privacy_laws.table(options), "default_law": privacy_laws.default_law(options), "warn_days": privacy_laws.warn_days(options),
            "statement": "These are starting points, not legal advice. A lawyer must confirm them for you."}


# ── Many people ─────────────────────────────────────────────────────────────
class FileIn(Strict):
    csv: SecretStr = Field(max_length=privacy_requests.MOST_BYTES)
    reason: str = Field(min_length=1, max_length=2000)
    law: Optional[str] = Field(None, max_length=20)
    save: bool = False  # false: only check the file


class ManyIn(Strict):
    erasure_request_ids: List[UUID] = Field(min_length=1, max_length=500)


@router.post("/erasures/upload")
def upload(body: FileIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    """CSV with the column ``person``, and if wanted ``reason``, ``law`` and ``reference``."""
    try:
        rows = privacy_requests.read_file(body.csv.get_secret_value().encode("utf-8", "replace"))
        out = privacy_requests.take_file(db, rows, reason=body.reason, law=body.law, save=body.save, bank_id=user.bank_id,
                                         sub_tenant_id=user.sub_tenant_id, requested_by=user.user_id, actor=actor(user))
    except privacy_requests.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    except privacy.KeyMissing as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))
    if body.save:
        db.commit()
    else:
        db.rollback()
    return out


@router.post("/erasures/approve-many")
def approve_many(body: ManyIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Approves what this user may approve, and says why not for the others. They start within a minute."""
    try:
        privacy.hash_key()
    except privacy.KeyMissing as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))
    wanted = sorted(set(body.erasure_request_ids))
    found = {r.erasure_request_id: r for r in scoped(db.query(ErasureRequest), ErasureRequest, user).filter(
        ErasureRequest.erasure_request_id.in_(wanted)).order_by(ErasureRequest.erasure_request_id).populate_existing().with_for_update()}
    approved, refused = [], []
    for request_id in wanted:
        req = found.get(request_id)
        reason = ("Not found" if req is None else "A different person must approve this request" if req.requested_by == user.user_id
                  else None if req.status in ("requested", "failed") else f"This request is {req.status}")
        if reason:
            refused.append({"erasure_request_id": str(request_id), "reason": reason})
            continue
        again = req.status == "failed"
        req.status, req.approved_by, req.approved_at = "approved", user.user_id, privacy.now()
        privacy_erasure.record(db, req, actor(user), "approved", again=again)
        approved.append(str(request_id))
    db.commit()
    return {"approved": approved, "refused": refused}


# ── Intakes ─────────────────────────────────────────────────────────────────
class IntakeIn(Strict):
    name: str = Field(min_length=1, max_length=255)
    law: Optional[str] = Field(None, max_length=20)
    callback_url: Optional[str] = Field(None, max_length=1024)


def _intake_out(i: PrivacyIntake) -> Dict[str, Any]:
    return {"privacy_intake_id": str(i.privacy_intake_id), "name": i.name, "law": i.law, "callback_url": i.callback_url,
            "created_by": str(i.created_by), "created_at": i.created_at, "last_used_at": i.last_used_at, "revoked_at": i.revoked_at}


@router.get("/intakes")
def list_intakes(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    rows = scoped(db.query(PrivacyIntake), PrivacyIntake, user).order_by(PrivacyIntake.created_at.desc()).all()
    failing = dict(db.query(RequestFacts.privacy_intake_id, RequestFacts.tell_error).filter(
        RequestFacts.privacy_intake_id.in_([r.privacy_intake_id for r in rows]), RequestFacts.tell_error.isnot(None))) if rows else {}
    return [{**_intake_out(r), "callback_error": failing.get(r.privacy_intake_id)} for r in rows]


@router.post("/intakes", status_code=status.HTTP_201_CREATED)
def create_intake(body: IntakeIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """The token and the secret for signatures are in this answer only."""
    if body.law and body.law not in privacy_laws.LAWS:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Unknown law")
    if body.callback_url:
        try:
            public_http.parse(body.callback_url)
        except public_http.BlockedAddress as exc:
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    token, secret = privacy_requests.new_token(), privacy_requests.new_token() if body.callback_url else None
    row = PrivacyIntake(bank_id=user.bank_id, name=body.name, token_hash=privacy_requests.token_hash(token), law=body.law,
                        callback_url=body.callback_url, callback_secret_encrypted=encrypt_secret(secret) if secret else None,
                        created_by=user.user_id)
    db.add(row)
    db.flush()
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="privacy_intake", subject=str(row.privacy_intake_id),
                    body={"action": "created", "callback": bool(body.callback_url)})
    db.commit()
    return {**_intake_out(row), "token": token, "callback_secret": secret}


@router.post("/intakes/{intake_id}/revoke")
def revoke_intake(intake_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    row = scoped(db.query(PrivacyIntake), PrivacyIntake, user).filter(PrivacyIntake.privacy_intake_id == intake_id).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    if row.revoked_at is None:
        row.revoked_at = privacy.now()
        evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="privacy_intake", subject=str(intake_id), body={"action": "revoked"})
        db.commit()
    return _intake_out(row)


# ── What the system outside calls ───────────────────────────────────────────
class OutsideIn(Strict):
    person: SecretStr = Field(min_length=1, max_length=512)
    reason: str = Field("Requested through a connected system", min_length=1, max_length=2000)
    reference: Optional[str] = Field(None, min_length=1, max_length=255)
    law: Optional[str] = Field(None, max_length=20)


def intake(request: Request, db: Session = Depends(get_db)) -> PrivacyIntake:
    kind, _, token = request.headers.get("authorization", "").partition(" ")
    row = (db.query(PrivacyIntake).filter(PrivacyIntake.token_hash == privacy_requests.token_hash(token.strip()),
                                          PrivacyIntake.revoked_at.is_(None)).first() if kind.lower() == "bearer" else None)
    if row is None:
        raise HTTPException(status.HTTP_401_UNAUTHORIZED, detail="The token is missing, wrong or revoked", headers={"WWW-Authenticate": "Bearer"})
    on = privacy.owned(db.query(ModuleSetting.enabled), ModuleSetting, row.bank_id).filter(ModuleSetting.module == "privacy").scalar()
    if not on:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The privacy module is switched off")
    return row


async def _body(request: Request, _: PrivacyIntake = Depends(intake)) -> OutsideIn:
    raw = b""
    async for part in request.stream():
        raw += part
        if len(raw) > MOST_BODY:
            raise HTTPException(status.HTTP_413_REQUEST_ENTITY_TOO_LARGE, detail="The request is too large")
    try:
        return OutsideIn.model_validate(json.loads(raw))
    except (ValueError, RecursionError):  # its text could repeat the person
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY,
                            detail="Send JSON with 'person', and if wanted 'reason', 'reference' and 'law'") from None


def _known(db: Session, source: PrivacyIntake, reference: str) -> Optional[RequestFacts]:
    return db.query(RequestFacts).filter(RequestFacts.privacy_intake_id == source.privacy_intake_id,
                                         RequestFacts.external_ref == reference).first()


@public.post("/erasures", status_code=status.HTTP_201_CREATED)
def request_from_outside(response: Response, body: OutsideIn = Depends(_body), source: PrivacyIntake = Depends(intake),
                         db: Session = Depends(get_db)) -> Dict[str, Any]:
    """The same ``reference`` again gives the request made before, so a call can be repeated safely."""
    person = body.person.get_secret_value()
    source = db.query(PrivacyIntake).filter(PrivacyIntake.privacy_intake_id == source.privacy_intake_id).with_for_update().one()
    source.last_used_at = privacy.now()
    try:
        facts = _known(db, source, body.reference) if body.reference else None
        if facts is not None:
            req = db.get(ErasureRequest, facts.erasure_request_id)
            if not privacy.is_person(person, req.person_hash):
                raise HTTPException(status.HTTP_409_CONFLICT, detail="This reference was already used for another person")
            db.commit()
            response.status_code = status.HTTP_200_OK
            return privacy_requests.outside(req, facts)
        req = privacy_requests.create(db, bank_id=source.bank_id, sub_tenant_id=None, person=person, reason=body.reason,
                                      requested_by=source.created_by, actor=f"intake:{source.privacy_intake_id}", law=body.law or source.law,
                                      origin="intake", intake=source.privacy_intake_id, reference=body.reference)
    except privacy.KeyMissing as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))
    except privacy_requests.Refused as exc:
        if exc.already:
            raise HTTPException(status.HTTP_409_CONFLICT, detail="This person already has an open request")
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    db.commit()
    return privacy_requests.outside(req, db.get(RequestFacts, req.erasure_request_id))


@public.get("/erasures/{request_id}")
def status_for_outside(request_id: UUID, source: PrivacyIntake = Depends(intake), db: Session = Depends(get_db)) -> Dict[str, Any]:
    facts = db.get(RequestFacts, request_id)
    if facts is None or facts.privacy_intake_id != source.privacy_intake_id:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return privacy_requests.outside(db.get(ErasureRequest, request_id), facts)
