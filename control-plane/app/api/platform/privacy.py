"""Privacy erasure and proof (#3). Routes: contract/api.md.

The person's value arrives here once and is encrypted at once. No answer, log line, ledger
entry or error message may repeat it, so request errors are reported without their input.
"""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from fastapi.exceptions import RequestValidationError
from fastapi.routing import APIRoute
from pydantic import AwareDatetime, Field, SecretStr
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.platform import ErasureRequest, LegalHold, PlatformJob, SuppressedPerson
from app.models.source_destination import Destination
from app.schemas.platform import Strict
from app.services.platform import (
    evidence, privacy, privacy_carry, privacy_certificate, privacy_erasure, privacy_proof, privacy_requests, privacy_sign, privacy_suppress,
)
from app.services.platform.privacy_models import PrivacyConfirmation, RequestFacts
from app.services.platform.privacy_tables import gaps, known_columns, survey


class QuietRoute(APIRoute):
    """FastAPI repeats the rejected input in its 422 answers. Here that could be the person."""

    def get_route_handler(self):
        handler = super().get_route_handler()

        async def quiet(request):
            try:
                return await handler(request)
            except RequestValidationError as exc:
                raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=[
                    {"loc": [str(p) for p in e["loc"]], "type": e["type"], "msg": "Missing or not valid"}
                    for e in exc.errors()]) from None

        return quiet


router = APIRouter(dependencies=[Depends(module_enabled("privacy"))], route_class=QuietRoute)
can_request = require_permission("privacy:request")
can_approve = require_permission("privacy:approve")


class ErasureIn(Strict):
    person: SecretStr = Field(min_length=1, max_length=512)
    reason: str = Field(min_length=1, max_length=2000)
    law: Optional[str] = Field(None, max_length=20)  # none: the default of the settings


class HoldIn(Strict):
    reason: str = Field(min_length=1, max_length=2000)
    person: Optional[SecretStr] = Field(None, min_length=1, max_length=512)  # none = every person
    table_ref: Optional[str] = Field(None, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")  # none = every table
    starts_at: Optional[AwareDatetime] = None
    ends_at: Optional[AwareDatetime] = None


class ProofIn(Strict):
    table_ref: str = Field(min_length=3, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")


def _hash(person: str) -> str:
    if not privacy.normalize(person):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The person is empty")
    try:
        return privacy.person_hash(person)
    except privacy.KeyMissing as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))


def _no_person_in(reason: str, person: str) -> None:
    if privacy.mentions(reason, person):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY,
                            detail="The reason is kept after the person is erased. Do not write the person's value in it")


def _locked(db: Session, model, key, value: UUID, user: CurrentUser):
    row = scoped(db.query(model), model, user).filter(key == value).populate_existing().with_for_update().first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


def _conflict(detail: str) -> HTTPException:
    return HTTPException(status.HTTP_409_CONFLICT, detail=detail)


# ── Readiness ───────────────────────────────────────────────────────────────
@router.get("/readiness")
def readiness(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    tables = survey(db, user.bank_id)
    known, checked = known_columns(db, user.bank_id)
    uncovered = [t for _, t in sorted(tables.items()) if not t.covered]
    try:
        key_set = bool(privacy.hash_key())
    except privacy.KeyMissing:
        key_set = False
    missed = gaps(tables) + [{"table_ref": ref, "reason": f"Writing to this table stops. {field.reason}"}
                             for ref, field in sorted(privacy_carry.fields(db, user.bank_id, tables).items()) if field.name is None]
    writers = {f.connection_id for t in tables.values() if t.covered for f in t.feeds}
    recently = privacy.now() - privacy_suppress.VALID_FOR * 2
    return {
        "tables": len(tables),
        "with_person_key": sum(1 for t in tables.values() if t.person_key),
        "without_person_key": [t.table_ref for t in uncovered if not t.person_key],
        "unchecked_columns": len(known - checked),
        # Which kinds of destination hold each table. An erasure goes to all of them.
        "stored_in": {t.table_ref: sorted({e for e in t.engines.values() if e}) for t in tables.values()},
        "ready": key_set and bool(tables) and not missed,
        # Also copies that nothing writes any more: of deleted connections, old names and tables that are switched off.
        "not_covered": missed,
        "person_hash_key_set": key_set,
        # Active connections whose writer does not check the do-not-load list.
        "unguarded_connections": [str(c) for c in privacy_suppress.unguarded(db, user.bank_id, writers, recently)],
    }


# ── Erasures ────────────────────────────────────────────────────────────────
def _erasures_out(db: Session, rows: List[ErasureRequest]) -> List[Dict[str, Any]]:
    facts = privacy_requests.facts_of(db, [r.erasure_request_id for r in rows])
    places: Dict[UUID, List[int]] = {}
    for request_id, confirmed in (db.query(PrivacyConfirmation.erasure_request_id, PrivacyConfirmation.confirmed_at)
                                  .filter(PrivacyConfirmation.erasure_request_id.in_([r.erasure_request_id for r in rows]))):
        count = places.setdefault(request_id, [0, 0])
        count[0] += 1
        count[1] += confirmed is None
    ids = {e["destination_id"] for r in rows for e in (r.plan or {}).get("tables", {}).values()}
    names = {str(i): name for i, name in db.query(Destination.destination_id, Destination.destination_name)
             .filter(Destination.destination_id.in_(ids))} if ids else {}
    return [{**_erasure_out(r, facts.get(r.erasure_request_id), names), "places": places.get(r.erasure_request_id, [0, 0])[0],
             "places_open": places.get(r.erasure_request_id, [0, 0])[1]} for r in rows]


def _erasure_out(req: ErasureRequest, facts: Optional[RequestFacts], names: Dict[str, str]) -> Dict[str, Any]:
    plan, result = req.plan or {}, req.result or {}
    return {
        "erasure_request_id": str(req.erasure_request_id), "status": req.status, "deadline": req.deadline,
        "requested_by": str(req.requested_by), "approved_by": str(req.approved_by) if req.approved_by else None,
        "created_at": req.created_at, "closed_at": req.closed_at, "reason": plan.get("reason"),
        "failed_because": result.get("failed"), "waiting_for_connections": plan.get("waiting_for", []),
        "waiting_because": plan.get("waiting_because"), "dead_letters": plan.get("letters"),
        "tables": [{"table_ref": e["table_ref"], "destination_id": e["destination_id"], "engine": e.get("engine", "iceberg"),
                    "destination": names.get(e["destination_id"]), "rows": e["rows"], "status": e["status"],
                    "verified_at": e.get("verified_at"), "error": e.get("error")}
                   for e in plan.get("tables", {}).values()],
        "not_covered": plan.get("not_covered", []),
        "law": facts.law if facts else None, "origin": facts.origin if facts else "console",
        "reference": facts.external_ref if facts else None, "answer_error": facts.tell_error if facts else None,
        "left_out": [x["table_ref"] for x in facts.excluded] if facts else [],
    }


@router.post("/erasures", status_code=status.HTTP_201_CREATED)
def request_erasure(body: ErasureIn, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    try:
        req = privacy_requests.create(db, bank_id=user.bank_id, sub_tenant_id=user.sub_tenant_id, person=body.person.get_secret_value(),
                                      reason=body.reason, requested_by=user.user_id, actor=actor(user), law=body.law)
    except privacy.KeyMissing as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))
    except privacy_requests.Refused as exc:
        raise HTTPException(status.HTTP_409_CONFLICT if exc.already else status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    db.commit()
    return _erasures_out(db, [req])[0]


@router.get("/erasures")
def list_erasures(request_status: Optional[str] = Query(None, alias="status"), limit: int = Query(100, ge=1, le=500),
                  db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    query = scoped(db.query(ErasureRequest), ErasureRequest, user)
    if request_status:
        query = query.filter(ErasureRequest.status == request_status)
    return _erasures_out(db, query.order_by(ErasureRequest.created_at.desc()).limit(limit).all())


def _erasure(db: Session, request_id: UUID, user: CurrentUser) -> ErasureRequest:
    req = (scoped(db.query(ErasureRequest), ErasureRequest, user)
           .filter(ErasureRequest.erasure_request_id == request_id).first())
    if req is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return req


@router.get("/erasures/{request_id}")
def get_erasure(request_id: UUID, db: Session = Depends(get_db),
                user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    return _erasures_out(db, [_erasure(db, request_id, user)])[0]


@router.post("/erasures/{request_id}/approve")
def approve_erasure(request_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Approve a new request, or run a failed one again."""
    req = _locked(db, ErasureRequest, ErasureRequest.erasure_request_id, request_id, user)
    if req.requested_by == user.user_id:
        raise _conflict("A different person must approve this request")
    if req.status not in ("requested", "failed"):
        raise _conflict(f"This request is {req.status}")
    if _hash_key_problem():
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=_hash_key_problem())
    again = req.status == "failed"
    req.status, req.approved_by, req.approved_at = "approved", user.user_id, privacy.now()
    privacy_erasure.record(db, req, actor(user), "approved", again=again)
    db.flush()
    privacy_erasure.advance(db, req)
    db.commit()
    return _erasures_out(db, [req])[0]


def _hash_key_problem() -> Optional[str]:
    try:
        privacy.hash_key()
    except privacy.KeyMissing as exc:
        return str(exc)
    return None


@router.post("/erasures/{request_id}/reject")
def reject_erasure(request_id: UUID, db: Session = Depends(get_db),
                   user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Close a request without erasing (further). Also ends one that is blocked or has failed."""
    req = _locked(db, ErasureRequest, ErasureRequest.erasure_request_id, request_id, user)
    if req.requested_by == user.user_id:
        raise _conflict("A different person must decide on this request")
    if req.status not in ("requested", "blocked_by_hold", "failed"):
        raise _conflict(f"This request is {req.status}")
    privacy_erasure.reject(db, req, user.user_id, actor(user))
    db.commit()
    return _erasures_out(db, [req])[0]


@router.get("/erasures/{request_id}/certificate")
def get_certificate(request_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    req = _erasure(db, request_id, user)
    if req.status != "completed":
        raise _conflict("A certificate exists only for a completed erasure")
    made = privacy_sign.signed(db, privacy_certificate.build(db, req))
    db.commit()  # the installation's key may have been made just now
    return made


# ── Legal holds ─────────────────────────────────────────────────────────────
def _hold_out(h: LegalHold) -> Dict[str, Any]:
    return {
        "legal_hold_id": str(h.legal_hold_id), "reason": h.reason, "table_ref": h.table_ref,
        "one_person": h.person_hash is not None, "starts_at": h.starts_at, "ends_at": h.ends_at,
        "active": h.released_at is None and h.starts_at <= privacy.now() and (h.ends_at is None or h.ends_at > privacy.now()),
        "requested_by": str(h.requested_by),
        "release_requested_by": str(h.release_requested_by) if h.release_requested_by else None,
        "released_by": str(h.released_by) if h.released_by else None, "released_at": h.released_at,
    }


def _record_hold(db: Session, user: CurrentUser, hold: LegalHold, action: str) -> None:
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="hold", subject=str(hold.legal_hold_id),
                    body={"action": action, "table_ref": hold.table_ref, "one_person": hold.person_hash is not None})


@router.get("/holds")
def list_holds(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return [_hold_out(h) for h in scoped(db.query(LegalHold), LegalHold, user).order_by(LegalHold.created_at.desc())]


@router.post("/holds", status_code=status.HTTP_201_CREATED)
def create_hold(body: HoldIn, db: Session = Depends(get_db),
                user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    person_hash = None
    if body.person is not None:
        person = body.person.get_secret_value()
        person_hash = _hash(person)
        _no_person_in(body.reason, person)
    starts: datetime = body.starts_at or privacy.now()
    if body.ends_at and body.ends_at <= starts:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The hold ends before it starts")
    hold = LegalHold(bank_id=user.bank_id, sub_tenant_id=user.sub_tenant_id, created_by=user.user_id,
                     reason=body.reason, table_ref=body.table_ref.lower() if body.table_ref else None,
                     person_hash=person_hash, starts_at=starts, ends_at=body.ends_at, requested_by=user.user_id)
    db.add(hold)
    db.flush()
    _record_hold(db, user, hold, "created")
    running = scoped(db.query(ErasureRequest), ErasureRequest, user).filter(
        ErasureRequest.status.in_(("running", "verifying"))).all()
    touched = [str(r.erasure_request_id) for r in running if hold in privacy_erasure.held(db, r)]
    db.commit()
    # A table already being rewritten may still finish. Say so instead of implying it was stopped.
    return {**_hold_out(hold), "erasures_already_running": touched}


@router.post("/holds/{hold_id}/request-release")
def request_release(hold_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    hold = _locked(db, LegalHold, LegalHold.legal_hold_id, hold_id, user)
    if hold.released_at is not None:
        raise _conflict("This hold is already released")
    if hold.release_requested_by is not None:
        raise _conflict("The release was already requested")
    hold.release_requested_by = user.user_id
    _record_hold(db, user, hold, "release_requested")
    db.commit()
    return _hold_out(hold)


@router.post("/holds/{hold_id}/release")
def release_hold(hold_id: UUID, db: Session = Depends(get_db),
                 user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    hold = _locked(db, LegalHold, LegalHold.legal_hold_id, hold_id, user)
    if hold.released_at is not None:
        raise _conflict("This hold is already released")
    if hold.release_requested_by is None:
        raise _conflict("Someone must request the release first")
    if hold.release_requested_by == user.user_id:
        raise _conflict("A different person must release this hold")
    hold.released_by, hold.released_at = user.user_id, privacy.now()
    _record_hold(db, user, hold, "released")
    left = scoped(db.query(RequestFacts.erasure_request_id), RequestFacts, user).filter(
        RequestFacts.excluded.contains([{"holds": [str(hold_id)]}])).all()
    db.commit()
    # These erasures left the table out because of the hold. Whoever still must be erased there needs a new request.
    return {**_hold_out(hold), "left_out_of": [str(i) for (i,) in left]}


# ── Proofs ──────────────────────────────────────────────────────────────────
@router.post("/proofs", status_code=status.HTTP_202_ACCEPTED)
def start_proof(body: ProofIn, db: Session = Depends(get_db),
                user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    try:
        job = privacy_proof.queue(db, user.bank_id, body.table_ref.lower())
    except privacy_proof.CannotProve as exc:
        raise _conflict(str(exc))
    db.commit()
    return privacy_proof.outcome(job)


@router.get("/proofs")
def list_proofs(table_ref: Optional[str] = None, limit: int = Query(100, ge=1, le=500),
                db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    query = scoped(db.query(PlatformJob), PlatformJob, user).filter(PlatformJob.kind == privacy_proof.KIND)
    if table_ref:
        query = query.filter(PlatformJob.table_ref == table_ref.lower())
    return [privacy_proof.outcome(j) for j in query.order_by(PlatformJob.created_at.desc()).limit(limit)]


# ── People kept out ─────────────────────────────────────────────────────────
def _suppressed_out(row: SuppressedPerson, held: Dict[str, Any]) -> Dict[str, Any]:
    return {
        "suppressed_person_id": str(row.suppressed_person_id), "table_ref": row.table_ref,
        "connection_id": str(row.connection_id), "person_hash": row.person_hash, "since": row.created_at,
        "erasure_request_id": str(row.erasure_request_id) if row.erasure_request_id else None,
        "held_changes": held.get("held", 0), "last_held_at": held.get("last_seen"),
        "release_requested_by": str(row.release_requested_by) if row.release_requested_by else None,
        "carried_from": row.carried_from,
        "released_by": str(row.released_by) if row.released_by else None, "released_at": row.released_at,
    }


@router.get("/suppressed")
def list_suppressed(include_released: bool = False, limit: int = Query(500, ge=1, le=5000),
                    db: Session = Depends(get_db),
                    user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    held = privacy_suppress.held_changes(db, user.bank_id)
    query = scoped(db.query(SuppressedPerson), SuppressedPerson, user)
    if not include_released:
        query = query.filter(SuppressedPerson.released_at.is_(None))
    return [_suppressed_out(r, held.get(str(r.suppressed_person_id), {}))
            for r in query.order_by(SuppressedPerson.created_at.desc()).limit(limit)]


def _may_return(db: Session, suppressed_id: UUID, user: CurrentUser) -> SuppressedPerson:
    row = _locked(db, SuppressedPerson, SuppressedPerson.suppressed_person_id, suppressed_id, user)
    if row.released_at is not None:
        raise _conflict("This person is already released")
    open_request = (scoped(db.query(ErasureRequest.erasure_request_id), ErasureRequest, user)
                    .filter(ErasureRequest.person_hash == row.person_hash, ErasureRequest.closed_at.is_(None)).first())
    if open_request:
        raise _conflict("An erasure of this person is still open")
    return row


def _record_release(db: Session, user: CurrentUser, row: SuppressedPerson, action: str, **more: Any) -> None:
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="erasure", subject=str(row.erasure_request_id or row.suppressed_person_id),
                    body={"action": action, "table_ref": row.table_ref, **more})


@router.post("/suppressed/{suppressed_id}/request-release")
def ask_to_release_suppressed(suppressed_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    row = _may_return(db, suppressed_id, user)
    if row.release_requested_by is not None:
        raise _conflict("Someone already asked to let this person in again")
    row.release_requested_by, row.release_requested_at = user.user_id, privacy.now()
    _record_release(db, user, row, "release_requested")
    db.commit()
    return _suppressed_out(row, {})


@router.post("/suppressed/{suppressed_id}/release")
def release_suppressed(suppressed_id: UUID, db: Session = Depends(get_db),
                       user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Let the person into this table again, as someone else asked. Held changes were counted, not stored, so the
    table must be reloaded to bring them in: ``reload_needed``."""
    row = _may_return(db, suppressed_id, user)
    if row.release_requested_by is None:
        raise _conflict("Someone must ask to let this person in first")
    if row.release_requested_by == user.user_id:
        raise _conflict("A different person must decide this")
    held = privacy_suppress.release(db, row, user.user_id)
    _record_release(db, user, row, "released", asked_by=str(row.release_requested_by), held_changes=held)
    db.commit()
    return {**_suppressed_out(row, {}), "held_changes": held, "reload_needed": held > 0}
