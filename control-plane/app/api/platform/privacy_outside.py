"""Places outside from which this product erases by itself, the tasks of an erasure there, and the answers of other systems."""
from __future__ import annotations

import json
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import Field, SecretStr
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled
from app.api.platform.privacy import QuietRoute, can_approve
from app.api.platform.privacy_actions import _conflict, _one, _record_place
from app.auth.dependencies import CurrentUser, get_current_user
from app.database import get_db
from app.models.platform import ErasureRequest
from app.schemas.platform import Strict
from app.services.platform import privacy, privacy_apps, privacy_erasure, privacy_outside, privacy_places, privacy_setup, privacy_webhook
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace

router = APIRouter(dependencies=[Depends(module_enabled("privacy"))], route_class=QuietRoute)
public = APIRouter(route_class=QuietRoute)  # signed with the secret of a place
MOST_BODY = 20_000


class ItemIn(Strict):
    schema_name: Optional[str] = Field(None, alias="schema", max_length=255)
    name: str = Field(min_length=1, max_length=512)
    column: Optional[str] = Field(None, max_length=512)
    type: Optional[Literal["key", "hash", "set", "sorted set"]] = None
    in_value: bool = False


class SetupIn(Strict):
    way: Literal["ask", "database", "task", "kafka", "redis", "feast", "webhook", "hubspot", "stripe", "salesforce", "atlassian"]
    source_id: Optional[UUID] = None
    username: Optional[str] = Field(None, max_length=255)
    password: Optional[SecretStr] = Field(None, max_length=4000)
    items: List[ItemIn] = Field(default_factory=list, max_length=200)
    settings: Dict[str, Any] = Field(default_factory=dict)
    url: Optional[str] = Field(None, max_length=1024)
    new_secret: bool = False
    deadline_days: Optional[int] = Field(None, ge=1, le=365)


@router.get("/places/{place_id}/setup")
def get_setup(place_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    return privacy_setup.out(_one(db, PrivacyPlace, PrivacyPlace.privacy_place_id, place_id, user))


@router.put("/places/{place_id}/setup")
def put_setup(place_id: UUID, body: SetupIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """The answer has the secret of a webhook, once."""
    place = _one(db, PrivacyPlace, PrivacyPlace.privacy_place_id, place_id, user)
    given = {**body.model_dump(exclude={"password", "items"}), "password": body.password.get_secret_value() if body.password else None,
             "items": [i.model_dump(by_alias=True) for i in body.items]}
    given["settings"] = {k: v for k, v in body.settings.items()}
    try:
        secret = privacy_setup.save(db, place, body.way, given)
    except privacy_setup.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    _record_place(db, user, place, f"set up: {body.way}")
    db.commit()
    return {**privacy_setup.out(place), "secret": secret}


@router.post("/places/{place_id}/check")
def check_place(place_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Tries the login and its rights. Changes nothing there."""
    place = _one(db, PrivacyPlace, PrivacyPlace.privacy_place_id, place_id, user)
    if place.way not in ("database", "kafka", "redis", "feast", *privacy_apps.APPS):
        raise _conflict("There is nothing to check here")
    privacy_setup.check(db, place)
    db.commit()
    return privacy_setup.out(place)


# ── Tasks ───────────────────────────────────────────────────────────────────
def _task(db: Session, task_id: UUID, user: CurrentUser) -> tuple[PrivacyConfirmation, ErasureRequest]:
    row = _one(db, PrivacyConfirmation, PrivacyConfirmation.privacy_confirmation_id, task_id, user)
    if row.way == "ask":
        raise _conflict("Nothing more is set up for this place")
    return row, db.get(ErasureRequest, row.erasure_request_id)


def task_out(row: PrivacyConfirmation, who: Dict[UUID, str]) -> Dict[str, Any]:
    facts = row.facts or {}
    return {"way": row.way, "state": row.state, "error": row.error, "due_at": row.due_at, "next_at": row.next_at, "parts": facts.get("erased") or facts.get("parts") or [],
            "erased": bool(facts.get("erased")),
            "notes": facts.get("notes") or [], "looked_at": facts.get("looked_at"), "proof": facts.get("proof"), "checked": bool(facts.get("checked")),
            "approved_by": who.get(row.approved_by), "approved_at": row.approved_at}


class SeenIn(Strict):
    looked_at: str = Field(max_length=60)  # which numbers the approver saw


@router.post("/confirmations/{task_id}/approve")
def approve_rows(task_id: UUID, body: SeenIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """The second person has seen how many rows go in which tables."""
    row, req = _task(db, task_id, user)
    if row.state != "to_approve":
        raise _conflict("Nothing waits for an approval here")
    if user.user_id == req.requested_by:
        raise _conflict("A different person must approve this")
    if body.looked_at != row.facts.get("looked_at"):
        raise _conflict("The numbers have changed since you looked. Load the page again")
    if privacy_outside.held(db, req):
        raise _conflict("A legal hold covers this person or one of the tables, so nothing may be deleted")
    parts = row.facts["parts"]
    row.facts = {**row.facts, "approved": {f"{p['name']}, {p.get('how') or ''}": p["rows"] for p in parts}, **privacy_apps.approval(row)}
    row.state, row.approved_by, row.approved_at, row.next_at, row.error = "erase", user.user_id, privacy.now(), privacy.now(), None
    privacy_erasure.record(db, req, actor(user), "place_approved", place=row.name, parts=[{k: p[k] for k in ("name", "rows", "effect")} for p in parts])
    db.commit()
    return task_out(row, privacy_places.names(db, [row.approved_by]))


@router.post("/confirmations/{task_id}/again")
def look_again(task_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """After somebody has removed what was in the way."""
    row, req = _task(db, task_id, user)
    if row.confirmed_at is not None or row.state in ("open", "looking", "erasing", "checking", "cancelled"):
        raise _conflict("This task is done or being worked on")
    facts = db.get(privacy_outside.RequestFacts, row.erasure_request_id)
    if facts is None or not facts.person_for_places:
        raise _conflict("The person's value was wiped, so nothing more can be done here. Make a new request")
    place = db.get(PrivacyPlace, row.privacy_place_id)
    if place.way in ("ask", "task"):
        raise _conflict("This place is not one that this product erases from any more")
    gone = ("back", "tries", "told_late", "job_id") + (("kept", "approved_ids") if row.way != place.way else ())
    row.way, row.error, row.next_at = place.way, None, privacy.now()
    row.state = "send" if place.way == "webhook" else "look"
    row.facts = {k: v for k, v in row.facts.items() if k not in gone}
    privacy_erasure.record(db, req, actor(user), "place_again", place=row.name)
    db.commit()
    return task_out(row, {})


@router.get("/confirmations/{task_id}/task")
def signed_task(task_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    """The signed document for the owner of the system. It can be checked like a certificate."""
    row, _ = _task(db, task_id, user)
    if not row.facts.get("task"):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This place has no signed task")
    return row.facts["task"]


class CompareIn(Strict):
    person: SecretStr = Field(max_length=1024)


@router.post("/confirmations/{task_id}/is-it")
def is_it(task_id: UUID, body: CompareIn, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, bool]:
    """Whether a value is the person of this task, so that the owner does not delete somebody else. Only for the person responsible."""
    row, req = _task(db, task_id, user)
    if row.responsible_id != user.user_id:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="Only the person responsible for this place can ask this")
    same = privacy.is_person(body.person.get_secret_value(), req.person_hash)
    asked = int(row.facts.get("asked", 0)) + 1
    if asked > 20:
        raise HTTPException(status.HTTP_429_TOO_MANY_REQUESTS, detail="This was asked 20 times. Ask the person who made the request")
    row.facts = {**row.facts, "asked": asked}
    privacy_erasure.record(db, req, actor(user), "place_compared", place=row.name, same=same)
    db.commit()
    return {"same": same}


# ── Answers of other systems ────────────────────────────────────────────────
async def _raw(request: Request) -> bytes:
    raw = b""
    async for part in request.stream():
        raw += part
        if len(raw) > MOST_BODY:
            raise HTTPException(status.HTTP_413_REQUEST_ENTITY_TOO_LARGE, detail="The request is too large")
    return raw


@public.post("/erasure-answers/{answer_id}")
def answer(answer_id: UUID, request: Request, raw: bytes = Depends(_raw), db: Session = Depends(get_db)) -> Dict[str, str]:
    row = db.query(PrivacyConfirmation).filter(PrivacyConfirmation.privacy_confirmation_id == answer_id, PrivacyConfirmation.way == "webhook").with_for_update().first()
    place = db.get(PrivacyPlace, row.privacy_place_id) if row else None
    if place is None or place.way != "webhook" or not privacy_webhook.signed_well(place, request.headers.get("x-timestamp", ""), request.headers.get("x-signature", ""), raw):
        raise HTTPException(status.HTTP_401_UNAUTHORIZED, detail="The answer or its signature is not known")
    try:
        said = json.loads(raw)
        if not isinstance(said, dict) or said.get("status") not in privacy_webhook.ANSWERS:
            raise ValueError
    except (ValueError, RecursionError):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"Send JSON with 'status', one of {', '.join(privacy_webhook.ANSWERS)}, and 'proof'") from None
    if row.confirmed_at is None and row.state != "cancelled":
        privacy_webhook.answer(db, db.get(ErasureRequest, row.erasure_request_id), row, said)
    db.commit()
    return {"state": row.state}
