"""Privacy: tables left out because of a hold, places we cannot reach, and erasing everyone again."""
from __future__ import annotations

from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import Field, model_validator
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped
from app.api.platform.privacy import QuietRoute, can_approve, can_request
from app.auth.dependencies import CurrentUser, get_current_user
from app.database import get_db
from app.models.auth import User
from app.models.connection import Connection
from app.models.platform import ErasureRequest
from app.schemas.platform import Strict
from app.services.platform import evidence, privacy, privacy_again, privacy_erasure, privacy_known, privacy_outside, privacy_places
from app.services.platform.privacy_models import EraseAgainRun, KnownCopy, PrivacyConfirmation, PrivacyPlace, RequestFacts

router = APIRouter(dependencies=[Depends(module_enabled("privacy"))], route_class=QuietRoute)


def _one(db: Session, model, key, value: UUID, user: CurrentUser):
    row = scoped(db.query(model), model, user).filter(key == value).populate_existing().with_for_update().first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


def _conflict(text: str) -> HTTPException:
    return HTTPException(status.HTTP_409_CONFLICT, detail=text)


# ── Old copies ──────────────────────────────────────────────────────────────
class GoneIn(Strict):
    note: str = Field(min_length=3, max_length=500)  # how they know


@router.post("/copies/{known_copy_id}/gone")
def copy_is_gone(known_copy_id: UUID, body: GoneIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """A copy that nothing writes any more does not exist any more. Erasures stop naming it as not covered; the
    certificate says who said so."""
    row = _one(db, KnownCopy, KnownCopy.known_copy_id, known_copy_id, user)
    if row.gone_at is not None:
        raise _conflict("Someone already said that this copy is gone")
    try:
        privacy_known.say_gone(db, row, user.user_id, body.note)
    except privacy_known.StillFilled as exc:
        raise _conflict(str(exc))
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="erasure", subject=row.table_ref,
                    body={"action": "copy_said_gone", "table_ref": row.table_ref, "destination_id": str(row.destination_id)})
    db.commit()
    return {"known_copy_id": str(row.known_copy_id), "table_ref": row.table_ref, "gone_at": row.gone_at}


# ── Tables under a hold ─────────────────────────────────────────────────────
class LeaveOutIn(Strict):
    table_refs: List[str] = Field(max_length=1000)  # all that shall be left out; empty = none


@router.get("/erasures/{request_id}/holds")
def holds_of_request(request_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    """The holds in the way of this request, and the tables that could be left out because of them."""
    req = _one(db, ErasureRequest, ErasureRequest.erasure_request_id, request_id, user)
    refs = {t.table_ref for t in privacy_erasure.covered_tables(db, req.bank_id)}
    found = privacy.active_holds(db, req.bank_id, req.person_hash, refs)
    out = privacy_erasure.left_out(db, req)
    db.rollback()
    return {"holds": [{"legal_hold_id": str(h.legal_hold_id), "table_ref": h.table_ref, "reason": h.reason} for h in found],
            "tables": sorted({h.table_ref for h in found if h.table_ref}), "left_out": sorted(out),
            "blocks_everything": any(h.table_ref is None for h in found)}


@router.post("/erasures/{request_id}/leave-out")
def leave_out(request_id: UUID, body: LeaveOutIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Erase from all tables but these, on which a legal hold lies. The certificate names them."""
    req = _one(db, ErasureRequest, ErasureRequest.erasure_request_id, request_id, user)
    if req.requested_by == user.user_id:
        raise _conflict("A different person must decide this")
    if req.status not in ("requested", "blocked_by_hold", "failed"):
        raise _conflict(f"This request is {req.status}")
    chosen, out = sorted({r.lower() for r in body.table_refs}), []
    for ref in chosen:
        holds = [str(h.legal_hold_id) for h in privacy.active_holds(db, req.bank_id, req.person_hash, [ref]) if h.table_ref]
        if not holds:
            raise _conflict(f"No legal hold lies on the table {ref}, so it cannot be left out")
        out.append({"table_ref": ref, "holds": holds, "by": str(user.user_id), "at": privacy.now().isoformat()})
    facts = db.get(RequestFacts, request_id)
    if facts is None:
        facts = RequestFacts(erasure_request_id=request_id, bank_id=req.bank_id, origin="console", tell_tries=0)
        db.add(facts)
    facts.excluded = out
    privacy_erasure.record(db, req, actor(user), "tables_left_out", tables=[{"table_ref": x["table_ref"], "holds": x["holds"]} for x in out])
    db.commit()
    return {"left_out": chosen}


# ── Places ──────────────────────────────────────────────────────────────────
Kind = Literal["backup", "topic", "cache", "source", "feature_store", "export", "other"]


class PlaceIn(Strict):
    name: str = Field(min_length=1, max_length=255)
    kind: Kind
    how: Optional[str] = Field(None, max_length=2000)  # what the responsible person has to do there
    responsible_id: UUID


class AnswerIn(Strict):
    outcome: Literal["removed", "expires", "not_there"]
    note: Optional[str] = Field(None, max_length=2000)

    @model_validator(mode="after")
    def _day(self):
        if self.outcome == "expires" and not (self.note or "").strip():
            raise ValueError("say when")
        return self


def _places_out(db: Session, rows: List[PrivacyPlace]) -> List[Dict[str, Any]]:
    called = privacy_places.names(db, [r.responsible_id for r in rows])
    return [{"privacy_place_id": str(r.privacy_place_id), "name": r.name, "kind": r.kind, "how": r.how, "responsible_id": str(r.responsible_id),
             "responsible": called.get(r.responsible_id), "retired_at": r.retired_at, "way": r.way, "state": r.state, "reason": r.reason,
             "checked_at": r.checked_at, "found": (r.setup or {}).get("notes") or []} for r in rows]


def _check_responsible(db: Session, user: CurrentUser, responsible: UUID) -> None:
    if scoped(db.query(User.user_id), User, user).filter(User.user_id == responsible).first() is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The person responsible is not a user of this customer")


def _record_place(db: Session, user: CurrentUser, row: PrivacyPlace, action: str) -> None:
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="privacy_place", subject=str(row.privacy_place_id),
                    body={"action": action, "name": row.name, "kind": row.kind, "responsible_id": str(row.responsible_id)})


@router.get("/places")
def list_places(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return _places_out(db, scoped(db.query(PrivacyPlace), PrivacyPlace, user).filter(PrivacyPlace.retired_at.is_(None)).order_by(PrivacyPlace.name).all())


@router.get("/people-responsible")
def people_responsible(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, str]]:
    """Who can be responsible for a place."""
    return [{"user_id": str(i), "name": n} for i, n in scoped(db.query(User.user_id, User.username), User, user).order_by(User.username).limit(1000)]


@router.post("/places", status_code=status.HTTP_201_CREATED)
def add_place(body: PlaceIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    _check_responsible(db, user, body.responsible_id)
    row = PrivacyPlace(bank_id=user.bank_id, **body.model_dump())
    db.add(row)
    db.flush()
    _record_place(db, user, row, "added")
    db.commit()
    return _places_out(db, [row])[0]


@router.put("/places/{place_id}")
def change_place(place_id: UUID, body: PlaceIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    row = _one(db, PrivacyPlace, PrivacyPlace.privacy_place_id, place_id, user)
    _check_responsible(db, user, body.responsible_id)
    for name, value in body.model_dump().items():
        setattr(row, name, value)
    db.query(PrivacyConfirmation).filter(PrivacyConfirmation.privacy_place_id == place_id, PrivacyConfirmation.confirmed_at.is_(None)).update(
        {"responsible_id": body.responsible_id, "name": body.name, "kind": body.kind}, synchronize_session=False)
    _record_place(db, user, row, "changed")
    db.commit()
    return _places_out(db, [row])[0]


@router.post("/places/{place_id}/retire")
def retire_place(place_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Not asked for new erasures any more. Questions that are open stay open."""
    row = _one(db, PrivacyPlace, PrivacyPlace.privacy_place_id, place_id, user)
    if row.retired_at is None:
        row.retired_at = privacy.now()
        _record_place(db, user, row, "retired")
    db.commit()
    return _places_out(db, [row])[0]


@router.get("/confirmations")
def list_confirmations(erasure_request_id: Optional[UUID] = None, only_open: bool = False, limit: int = Query(500, ge=1, le=2000),
                       db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    query = (scoped(db.query(PrivacyConfirmation, PrivacyPlace.how, ErasureRequest.deadline), PrivacyConfirmation, user)
             .join(PrivacyPlace, PrivacyPlace.privacy_place_id == PrivacyConfirmation.privacy_place_id)
             .join(ErasureRequest, ErasureRequest.erasure_request_id == PrivacyConfirmation.erasure_request_id)
             .filter(ErasureRequest.status != "rejected"))
    if erasure_request_id:
        query = query.filter(PrivacyConfirmation.erasure_request_id == erasure_request_id)
    if only_open:
        query = query.filter(PrivacyConfirmation.confirmed_at.is_(None))
    rows = query.order_by(ErasureRequest.deadline, PrivacyConfirmation.name).limit(limit).all()
    from app.api.platform.privacy_outside import task_out  # it needs this file
    called = privacy_places.names(db, [i for c, _, _ in rows for i in (c.responsible_id, c.confirmed_by, c.approved_by)])
    return [{**task_out(c, called), "privacy_confirmation_id": str(c.privacy_confirmation_id), "erasure_request_id": str(c.erasure_request_id), "name": c.name, "kind": c.kind,
             "how": how, "deadline": deadline, "responsible": called.get(c.responsible_id), "mine": c.responsible_id == user.user_id,
             "outcome": c.outcome, "note": c.note, "confirmed_by": called.get(c.confirmed_by), "confirmed_at": c.confirmed_at}
            for c, how, deadline in rows]


@router.post("/confirmations/{confirmation_id}")
def confirm(confirmation_id: UUID, body: AnswerIn, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    row = _one(db, PrivacyConfirmation, PrivacyConfirmation.privacy_confirmation_id, confirmation_id, user)
    if row.responsible_id != user.user_id:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="Only the person responsible for this place can confirm it")
    if row.confirmed_at is not None:
        raise _conflict("This place is already confirmed")
    if row.way != "ask" and row.state not in ("open", "stuck"):
        raise _conflict("This product is working on this place itself")
    req = db.get(ErasureRequest, row.erasure_request_id)
    if req.status == "rejected":
        raise _conflict("This request was rejected")
    if body.note and privacy.names_hash(body.note, req.person_hash):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The note is kept after the person is erased. Do not write the person's value in it")
    row.outcome, row.note, row.confirmed_by = body.outcome, body.note, user.user_id
    if row.way == "task" and body.outcome != "expires" and (db.get(PrivacyPlace, row.privacy_place_id).setup or {}).get("source_id"):
        row.state, row.next_at, row.error = "check", privacy.now(), None  # we look ourselves before it counts as done
    elif row.way == "ask":
        row.confirmed_at = privacy.now()
    else:
        privacy_outside.done(db, req, row, body.outcome)
    privacy_erasure.record(db, req, actor(user), "place_confirmed", place=row.name, kind=row.kind, outcome=row.outcome)
    db.commit()
    return {"privacy_confirmation_id": str(confirmation_id), "outcome": row.outcome, "confirmed_at": row.confirmed_at}


# ── After a restore ─────────────────────────────────────────────────────────
class AgainIn(Strict):
    reason: str = Field(min_length=1, max_length=2000)
    connection_id: Optional[UUID] = None
    table_ref: Optional[str] = Field(None, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")

    @model_validator(mode="after")
    def _where(self):
        if (self.connection_id is None) == (self.table_ref is None):
            raise ValueError("a table or a connection")
        return self


def _run_out(db: Session, r: EraseAgainRun) -> Dict[str, Any]:
    plan = r.plan or {}
    return {"erase_again_run_id": str(r.erase_again_run_id), "reason": r.reason, "connection_id": str(r.connection_id) if r.connection_id else None,
            "table_ref": r.table_ref, "status": r.status, "requested_by": str(r.requested_by), "approved_by": str(r.approved_by) if r.approved_by else None,
            "created_at": r.created_at, "closed_at": r.closed_at, "failed_because": plan.get("failed"), "waiting_for_connections": plan.get("waiting_for", []),
            "tables": [{k: e.get(k) for k in ("table_ref", "destination_id", "engine", "people", "protected", "rows", "status", "verified_at", "error")}
                       for e in plan.get("tables", {}).values()],
            "not_covered": plan.get("not_covered", []), "nobody_erased_from": plan.get("nobody_erased_from", [])}


@router.get("/erase-again")
def list_runs(limit: int = Query(50, ge=1, le=500), db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return [_run_out(db, r) for r in scoped(db.query(EraseAgainRun), EraseAgainRun, user).order_by(EraseAgainRun.created_at.desc()).limit(limit)]


@router.post("/erase-again", status_code=status.HTTP_201_CREATED)
def request_run(body: AgainIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    if body.connection_id and scoped(db.query(Connection.connection_id), Connection, user).filter(Connection.connection_id == body.connection_id).first() is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    run = EraseAgainRun(bank_id=user.bank_id, reason=body.reason, connection_id=body.connection_id, table_ref=body.table_ref and body.table_ref.lower(),
                        status="requested", plan={}, requested_by=user.user_id)
    tables = privacy_again.tables_of(db, run)
    if not any(privacy_again.erased_from(db, user.bank_id, ref) for ref in tables):
        raise _conflict("Nobody was erased from these tables before, so there is nobody to erase again")
    db.add(run)
    db.flush()
    privacy_again.record(db, run, actor(user), "requested", table_ref=run.table_ref, connection_id=body.connection_id and str(body.connection_id))
    db.commit()
    return _run_out(db, run)


def _decide(db: Session, run_id: UUID, user: CurrentUser) -> EraseAgainRun:
    run = _one(db, EraseAgainRun, EraseAgainRun.erase_again_run_id, run_id, user)
    if run.requested_by == user.user_id:
        raise _conflict("A different person must decide on this")
    if run.status != "requested":
        raise _conflict(f"This run is {run.status}")
    return run


@router.post("/erase-again/{run_id}/approve")
def approve_run(run_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    run = _decide(db, run_id, user)
    run.status, run.approved_by = "approved", user.user_id
    privacy_again.record(db, run, actor(user), "approved")
    db.commit()
    return _run_out(db, run)


@router.post("/erase-again/{run_id}/reject")
def reject_run(run_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    run = _decide(db, run_id, user)
    run.status, run.closed_at = "rejected", privacy.now()
    privacy_again.record(db, run, actor(user), "rejected")
    db.commit()
    return _run_out(db, run)
