"""The customer's own key, and who may read encrypted columns (see ``app/services/keys``)."""
from __future__ import annotations

import hashlib
import json
import secrets
from pathlib import Path
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID


from fastapi import APIRouter, Depends, HTTPException, status
from fastapi.responses import PlainTextResponse
from pydantic import Field, SecretStr
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped
from app.api.platform.privacy import QuietRoute, can_approve
from app.auth.dependencies import CurrentUser, get_current_user
from app.database import get_db
from app.models.platform import NO_BANK, KeyReference, TableRule
from app.schemas.platform import Strict
from app.services import keys
from app.services.keys import duckdb_reader, people, providers, rounds, store
from app.services.keys.models import CustomerDataKey, KeyReader
from app.services.platform import evidence, privacy_sealed
from app.services.platform.privacy import now
from app.utils.crypto import encrypt_secret

router = APIRouter(dependencies=[Depends(module_enabled("privacy"))], route_class=QuietRoute)


class KeyIn(Strict):
    name: str = Field(min_length=1, max_length=255)
    provider: Literal["aws_kms", "azure_kv", "gcp_kms", "vault"]
    address: str = Field(min_length=3, max_length=1024)
    region: Optional[str] = Field(None, max_length=60)
    login: Dict[str, SecretStr] = Field(default_factory=dict, max_length=6)
    confirm: Literal["I hold this key"]  # without it nobody, also not we, can read the stored logins again


class LoginIn(Strict):
    login: Dict[str, SecretStr] = Field(max_length=6)


class ReaderIn(Strict):
    name: str = Field(min_length=1, max_length=255)


def _plain(provider: str, login: Dict[str, SecretStr]) -> Dict[str, str]:
    unknown = set(login) - set(providers.PROVIDERS[provider].FIELDS)
    if unknown:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The login has a field that this key service does not know")
    return {k: v.get_secret_value() for k, v in login.items() if v.get_secret_value()}


def _refuse(exc: Exception) -> HTTPException:
    return HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY if isinstance(exc, providers.Invalid) else status.HTTP_409_CONFLICT, detail=str(exc))


def _ref(db: Session, value: UUID, user: CurrentUser) -> KeyReference:
    row = scoped(db.query(KeyReference), KeyReference, user).filter(
        KeyReference.key_reference_id == value, KeyReference.purpose == store.PURPOSE, KeyReference.active.is_(True)).with_for_update().first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


def _one_at_a_time(db: Session, user: CurrentUser) -> None:
    db.execute(func.pg_advisory_xact_lock(func.hashtext(f"customer data key {user.bank_id}")).select())
    if db.query(CustomerDataKey).filter(CustomerDataKey.active.is_(False), CustomerDataKey.bank_id.is_not_distinct_from(user.bank_id)).first():
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The last change of the key is still being carried out. Try again in some minutes")


@router.get("/keys")
def list_keys(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    rows = scoped(db.query(KeyReference), KeyReference, user).filter(KeyReference.purpose == store.PURPOSE, KeyReference.active.is_(True))
    data = {k.key_reference_id: k for k in scoped(db.query(CustomerDataKey), CustomerDataKey, user).order_by(CustomerDataKey.active)}
    places = {p.key_reference_id: p for p in keys.places(db, user.bank_id)}
    found = []
    for r in rows.order_by(KeyReference.created_at):
        p, key = places[r.key_reference_id], data.get(r.key_reference_id)
        found.append({"key_reference_id": str(r.key_reference_id), "name": r.name, "provider": r.provider, "address": r.address, "region": r.region,
                      "country": p.country, "proven": p.proven, "state": r.state, "reason": r.reason, "checked_at": r.checked_at, "in_use": p.in_use,
                      "wrapped_at": key.wrapped_at if key else None, "moving": bool(key and (not key.active or key.moved_at is None))})
    return {"keys": found, "people": people.counts(db, user.bank_id), "external_id": str(user.bank_id or NO_BANK),
            "providers": [{"provider": k, "label": v.LABEL, "fields": list(v.FIELDS)} for k, v in providers.PROVIDERS.items()]}


@router.post("/keys", status_code=status.HTTP_201_CREATED)
def use_key(body: KeyIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Tries the key, and then puts it in charge: a new data key is made and what is stored moves to it."""
    ref = KeyReference(bank_id=user.bank_id, created_by=user.user_id, purpose=store.PURPOSE, provider=body.provider, address=body.address.strip(), name=body.name,
                       login_encrypted=encrypt_secret(json.dumps(_plain(body.provider, body.login))), active=True, state="working", checked_at=now())
    try:
        place = providers.provider(body.provider, body.address, body.region, store.login_of(ref), str(user.bank_id or NO_BANK)).place()
        ref.region = place.region
        why = rounds.broken_rule(db, user.bank_id, place)
        if why:
            raise providers.Invalid(why)
        _one_at_a_time(db, user)
        rounds.try_out(store.service_of(ref))
        db.add(ref)
        db.flush()
        store.new_key(db, user.bank_id, ref)
    except providers.KeyProblem as exc:
        db.rollback()
        raise _refuse(exc)
    rounds.record(db, ref, actor(user), "in_use", region=ref.region)
    db.commit()
    return {"key_reference_id": str(ref.key_reference_id)}


@router.post("/keys/{key_reference_id}/check")
def check_key(key_reference_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    ref = _ref(db, key_reference_id, user)
    rounds.check(db, ref)
    db.commit()
    store.forget()
    return {"state": ref.state, "reason": ref.reason, "checked_at": ref.checked_at}


@router.put("/keys/{key_reference_id}/login")
def change_login(key_reference_id: UUID, body: LoginIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Another login for the same key. It is saved only if it can open what the key protects."""
    ref = _ref(db, key_reference_id, user)
    ref.login_encrypted = encrypt_secret(json.dumps(_plain(ref.provider, body.login)))
    state = rounds.check(db, ref)
    if state != "working":
        reason = ref.reason
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"Nothing was changed: {reason}")
    rounds.record(db, ref, actor(user), "login_changed")
    db.commit()
    store.forget()
    return {"state": state}


@router.post("/keys/{key_reference_id}/rotate")
def rotate(key_reference_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """A new data key, wrapped with the newest version of the customer's key. Everything stored moves to it."""
    ref = _ref(db, key_reference_id, user)
    _one_at_a_time(db, user)
    now_active = store.active(db, user.bank_id)
    if now_active is None or now_active.key_reference_id != ref.key_reference_id:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This key is not in use")
    return _switch(db, user, ref, ref, "rotated")


@router.post("/keys/stop")
def stop(db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Back to the key of this installation. The customer's key must still work, because everything is opened with it once."""
    _one_at_a_time(db, user)
    now_active = store.active(db, user.bank_id)
    if now_active is None or now_active.key_reference_id is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="No key of your own is in use")
    ref = _ref(db, now_active.key_reference_id, user)
    return _switch(db, user, ref, None, "stopped")


def _switch(db: Session, user: CurrentUser, ref: KeyReference, to: Optional[KeyReference], action: str) -> Dict[str, Any]:
    try:
        why = rounds.broken_rule(db, user.bank_id, None) if to is None else None
        if why:
            raise providers.Invalid(why)
        state = rounds.check(db, ref)
        if state != "working" and not (state == "forbidden" and to is None):  # a key that a rule forbids can be left, not renewed
            raise providers.Withdrawn(f"The key cannot be used now: {ref.reason}")
        store.new_key(db, user.bank_id, to)
    except providers.KeyProblem as exc:
        db.rollback()
        raise _refuse(exc)
    rounds.record(db, ref, actor(user), action)
    db.commit()
    return {"moving": True}


# ── Who may read encrypted columns ──────────────────────────────────────────
def _reader_out(r: KeyReader) -> Dict[str, Any]:
    return {"key_reader_id": str(r.key_reader_id), "name": r.name, "created_by": str(r.created_by), "created_at": r.created_at, "used_at": r.used_at,
            "approved_by": str(r.approved_by) if r.approved_by else None, "approved_at": r.approved_at, "ended_at": r.ended_at}


def token_hash(token: str) -> str:
    return hashlib.sha256(token.encode()).hexdigest()


@router.get("/key-readers")
def list_readers(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> list:
    return [_reader_out(r) for r in scoped(db.query(KeyReader), KeyReader, user).order_by(KeyReader.created_at.desc()).limit(200)]


@router.get("/key-readers/duckdb", response_class=PlainTextResponse)
def duckdb_file(_: CurrentUser = Depends(get_current_user)) -> PlainTextResponse:
    """The functions for DuckDB in Python. The file needs nothing of this product."""
    return PlainTextResponse(Path(duckdb_reader.__file__).read_text(encoding="utf-8"),
                             headers={"Content-Disposition": 'attachment; filename="dcraft_reader.py"'})


@router.post("/key-readers", status_code=status.HTTP_201_CREATED)
def add_reader(body: ReaderIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """The token is shown this once. It opens nothing until a second person agrees."""
    token = "rk_" + secrets.token_urlsafe(32)
    row = KeyReader(bank_id=user.bank_id, name=body.name, token_hash=token_hash(token), created_by=user.user_id)
    db.add(row)
    db.flush()
    _note(db, user, row, "asked")
    db.commit()
    return {**_reader_out(row), "token": token}


def _reader(db: Session, value: UUID, user: CurrentUser) -> KeyReader:
    row = scoped(db.query(KeyReader), KeyReader, user).filter(KeyReader.key_reader_id == value).with_for_update().first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    if row.ended_at:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This reader was ended")
    return row


def _note(db: Session, user: CurrentUser, row: KeyReader, action: str) -> None:
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="key_reader", subject=str(row.key_reader_id), body={"action": action, "name": row.name})


@router.post("/key-readers/{key_reader_id}/approve")
def approve_reader(key_reader_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    row = _reader(db, key_reader_id, user)
    if row.approved_by:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Someone already agreed to this reader")
    if row.created_by == user.user_id:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="A second person has to agree")
    row.approved_by, row.approved_at = user.user_id, now()
    _note(db, user, row, "approved")
    db.commit()
    return _reader_out(row)


@router.delete("/key-readers/{key_reader_id}")
def end_reader(key_reader_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    row = _reader(db, key_reader_id, user)
    row.ended_at = now()
    _note(db, user, row, "ended")
    db.commit()
    return _reader_out(row)


# ── Columns that are stored encrypted ───────────────────────────────────────
class ColumnsIn(Strict):
    table_ref: str = Field(min_length=3, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")
    columns: List[str] = Field(max_length=500)  # empty: new rows are stored in clear again
    hashed: List[str] = Field(default_factory=list, max_length=500)
    try_only: bool = False


@router.get("/encrypted-tables")
def encrypted_tables(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> list:
    rules = scoped(db.query(TableRule), TableRule, user).order_by(TableRule.table_ref)
    return [{"table_ref": r.table_ref, "person_key": r.person_key, "columns": r.sealed.get("columns") or [], "hashed": r.sealed.get("hashed") or []}
            for r in rules if r.sealed]


@router.put("/encrypted-tables")
def encrypt_columns(body: ColumnsIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_approve)) -> Dict[str, Any]:
    """Which columns of a table are stored encrypted with the key of the row's person. Writers follow within three minutes."""
    ref = body.table_ref.lower()
    rule = scoped(db.query(TableRule), TableRule, user).filter(TableRule.table_ref == ref).with_for_update().first()
    try:
        plan = privacy_sealed.choose(db, user.bank_id, ref, body.columns, body.hashed)
        if rule is None:
            raise privacy_sealed.Refused("Set the person key of this table first. It decides whose key a row is encrypted with")
    except privacy_sealed.Refused as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc))
    out = {"table_ref": ref, "columns": plan.columns, "hashed": plan.hashed, "notes": plan.notes}
    if body.try_only:
        db.rollback()
        return out
    privacy_sealed.save(rule, plan)
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="table_rule_change", subject=ref,
                    body={"encrypted_columns": plan.columns, "hashed": plan.hashed})
    db.commit()
    return out
