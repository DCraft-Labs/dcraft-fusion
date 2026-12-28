"""Data residency (#9): rule packs for privacy laws and the register of transfers."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import Field
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.schemas.platform import Strict
from app.services.platform import evidence, policyd, residency_packs, residency_register

enabled = module_enabled("residency")
router = APIRouter(dependencies=[Depends(enabled)])
can_write = require_permission("platform:write")


class ChosenIn(Strict):
    rules: List[str] = Field(min_length=1, max_length=50)


class NoteIn(Strict):
    connection_id: UUID
    place: str = Field(min_length=3, max_length=300)
    purpose: Optional[str] = Field(None, max_length=2000)
    legal_basis: Optional[str] = Field(None, max_length=200)
    safeguard: Optional[str] = Field(None, max_length=200)
    recipient: Optional[str] = Field(None, max_length=300)


@router.get("/packs")
def list_packs(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    return residency_packs.listed(db, user.bank_id)


@router.post("/packs/{pack_id}", status_code=status.HTTP_201_CREATED)
def add_rules(pack_id: str, body: ChosenIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """Create the chosen rules. They only watch until a person enforces them."""
    try:
        rows = residency_packs.add(db, user.bank_id, pack_id, body.rules, user.user_id)
    except residency_packs.Unknown:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="No such pack or rule")
    for row in rows:
        evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="policy_change", subject=str(row.policy_id),
                        body={"action": "create", "pack": pack_id, "module": row.module, "name": row.name, "scope": row.scope,
                              "rule": row.rule, "mode": row.mode})
    db.commit()
    return {"created": [row.policy_id for row in rows], **residency_packs.listed(db, user.bank_id)}


def _rows(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    try:
        return residency_register.build(db, bank_id)
    except policyd.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))


@router.get("/transfers")
def list_transfers(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    """What connections copy. Reading by engines, agents and models is on the map instead."""
    return _rows(db, user.bank_id)


@router.get("/transfers/export")
def export_transfers(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Response:
    return Response(residency_register.as_csv(_rows(db, user.bank_id)), media_type="text/csv; charset=utf-8",
                    headers={"Content-Disposition": 'attachment; filename="transfers.csv"', "Cache-Control": "no-store"})


@router.put("/transfers", status_code=status.HTTP_204_NO_CONTENT)
def write_note(body: NoteIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    values = body.model_dump(exclude={"connection_id", "place"})
    if not residency_register.note(db, user.bank_id, body.connection_id, body.place, actor(user), **values):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This connection does not send data there")
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="transfer_note", subject=f"connection:{body.connection_id}",
                    body={"place": body.place, **values})
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
