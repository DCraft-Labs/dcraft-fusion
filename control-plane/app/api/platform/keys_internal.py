"""Keys of people for the writers and the result proxy, and clear values for approved readers."""
from __future__ import annotations

import base64
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, FastAPI, Header, HTTPException, Request, Response, status
from fastapi.responses import JSONResponse
from pydantic import Field
from sqlalchemy.orm import Session

from app.api.platform.customer_keys import token_hash
from app.api.platform.deps import worker_token
from app.api.platform.privacy import QuietRoute
from app.database import get_db
from app.models.connection import Connection
from app.schemas.platform import Strict
from app.services.keys import KeyUnavailable, people, sealed
from app.services.keys.models import KeyReader
from app.services.platform import privacy, privacy_sealed
from app.services.platform.privacy import now

router = APIRouter(dependencies=[Depends(worker_token)], route_class=QuietRoute)
public = APIRouter(route_class=QuietRoute)  # a reader has a token of its own instead of a sign-in


class PeopleIn(Strict):
    connection_id: UUID
    people: List[str] = Field(max_length=people.MOST)


class OpenIn(Strict):
    token: str = Field(min_length=10, max_length=200)
    ids: List[UUID] = Field(max_length=people.MOST)


class ReadIn(Strict):
    values: List[str] = Field(max_length=people.MOST)


class HashesIn(ReadIn):
    token: str = Field(min_length=10, max_length=200)


class TokensIn(Strict):
    bank_id: Optional[UUID]


def refused(_: Request, exc: KeyUnavailable) -> JSONResponse:
    return JSONResponse({"detail": str(exc)}, status_code=status.HTTP_409_CONFLICT)


def attach(app: FastAPI) -> None:
    app.add_exception_handler(KeyUnavailable, refused)
    app.include_router(router, prefix="/api/v1/internal/keys", tags=["Keys internal"])
    app.include_router(public, prefix="/api/v1/public/keys", tags=["Keys, for approved readers"])


def _b64(raw: bytes) -> str:
    return base64.b64encode(raw).decode()


@router.post("/people")
def keys_of_people(body: PeopleIn, response: Response, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """For the writers of one connection. A person without a key gets one."""
    response.headers["Cache-Control"] = "no-store"
    conn = db.get(Connection, body.connection_id)
    if conn is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    if any(len(p) != 64 or set(p) - set("0123456789abcdef") for p in body.people):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="A person is given by the keyed hash")
    found = people.keys_for(db, conn.bank_id, [people.HASH, *body.people])
    db.commit()
    return {"valid_for_seconds": people.VALID_FOR, "hash_key": _b64(found[people.HASH].key),
            "keys": [{"id": found[p].key_id.hex, "key": _b64(found[p].key)} for p in body.people]}


def _reader(db: Session, token: str) -> KeyReader:
    row = db.query(KeyReader).filter(KeyReader.token_hash == token_hash(token), KeyReader.ended_at.is_(None), KeyReader.approved_at.isnot(None)).first()
    if row is None:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="This reader may not open encrypted columns")
    return row


def _open(db: Session, token: str, ids: List[UUID]) -> Dict[UUID, bytes]:
    reader = _reader(db, token)
    found = people.open_keys(db, reader.bank_id, ids)
    if found:
        db.query(KeyReader).filter(KeyReader.key_reader_id == reader.key_reader_id).update(
            {"unwritten": KeyReader.unwritten + len(found), "used_at": now()}, synchronize_session=False)
    db.commit()
    return found


@router.post("/open")
def open_for_proxy(body: OpenIn, response: Response, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """For our result proxy, which passes on the token of the reader."""
    response.headers["Cache-Control"] = "no-store"
    found = _open(db, body.token, body.ids)
    return {"keys": {i.hex: _b64(k) for i, k in found.items()}, "missing": [i.hex for i in body.ids if i not in found]}


def _hashes(db: Session, token: str, values: List[str]) -> List[str]:
    """What the column ``<name>_hash`` holds for these values, so that a query can filter and join by it."""
    reader = _reader(db, token)
    return privacy_sealed.as_stored(db, reader.bank_id, [privacy.person_hash(v) for v in values])


@router.post("/hashes")
def hashes_for_proxy(body: HashesIn, db: Session = Depends(get_db)) -> Dict[str, Any]:
    return {"hashes": _hashes(db, body.token, body.values)}


@router.post("/tokens")
def token_key(body: TokensIn, response: Response, db: Session = Depends(get_db)) -> Dict[str, Any]:
    response.headers["Cache-Control"] = "no-store"
    key = people.fixed_key(db, body.bank_id, people.TOKENS)
    db.commit()
    return {"valid_for_seconds": people.VALID_FOR, "key": _b64(key)}


@public.post("/read")
def read_values(body: ReadIn, response: Response, authorization: str = Header(""), db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Clear values for an approved reader, such as our DuckDB function. None: the key was destroyed, or the value is damaged.
    The keys themselves stay here, so that a reader cannot keep them past an erasure."""
    response.headers["Cache-Control"] = "no-store"
    wanted = [sealed.key_id(v) for v in body.values]
    found = _open(db, authorization.removeprefix("Bearer ").strip(), list({UUID(i) for i in wanted if i}))
    out: List[Optional[str]] = []
    for value, ident in zip(body.values, wanted):
        key = found.get(UUID(ident)) if ident else None
        try:
            out.append(value if ident is None else sealed.open_value(key, value) if key else None)
        except ValueError:
            out.append(None)
    return {"values": out}


@public.post("/hash")
def hash_values(body: ReadIn, authorization: str = Header(""), db: Session = Depends(get_db)) -> Dict[str, Any]:
    return {"values": _hashes(db, authorization.removeprefix("Bearer ").strip(), body.values)}
