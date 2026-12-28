"""Query cost firewall, fourth part: what moving data costs, from the bills of the cloud providers."""
from __future__ import annotations

import json
from datetime import datetime, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped, scoped_part
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.connection import Connection
from app.models.cost_more import CostBill
from app.services.platform import cost_bills, cost_transfers, evidence
from app.services.platform.cost_alerts import close_alert
from app.utils.crypto import encrypt_secret

router = APIRouter(dependencies=[Depends(module_enabled("cost"))])
can_write = require_permission("platform:write")


class BillConfig(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)
    bucket: str = Field("", max_length=63, pattern=r"^$|^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$")
    region: str = Field("", max_length=30, pattern=r"^[a-z0-9-]*$")
    username: str = Field("", max_length=128, pattern=r"^[A-Za-z0-9]*$")  # the access key ID
    container: str = Field("", max_length=200)
    prefix: str = Field("", max_length=500)
    export: str = Field("", max_length=128)
    table: str = Field("", max_length=300)
    location: str = Field("", max_length=30, pattern=r"^[A-Za-z0-9-]*$")
    project: str = Field("", max_length=100, pattern=r"^[a-z0-9.:-]*$")


NEEDED = {"aws": ("bucket", "region", "export", "username"), "azure": ("container", "export"), "gcp": ("table",)}
WHAT = {"bucket": "the bucket", "region": "the region of the bucket", "export": "the name of the export", "username": "the access key ID",
        "container": "the container", "table": "the table"}


def _whole_secret(cloud: str, value: str) -> None:
    if cloud == "azure" and ("sig=" not in value or "://" in value or any(c.isspace() for c in value.strip())):
        raise ValueError("Enter the shared access signature only, not the whole address. It holds sig=")
    if cloud == "gcp":
        try:
            ok = {"client_email", "private_key"} <= set(json.loads(value))
        except (ValueError, TypeError):
            ok = False
        if not ok:
            raise ValueError("Enter the whole JSON file of the service account key")


class BillIn(BaseModel):
    name: str = Field(min_length=1, max_length=255)
    cloud: Literal["aws", "azure", "gcp"]
    config: BillConfig
    secret: str = Field(min_length=1, max_length=20_000)
    tag: str = Field("fusion-connection", min_length=1, max_length=63)

    @model_validator(mode="after")
    def _complete(self) -> "BillIn":
        for name in NEEDED[self.cloud]:
            if not getattr(self.config, name):
                raise ValueError(f"Enter {WHAT[name]}")
        if self.cloud == "azure":
            cost_bills.check_container(self.config.container)
        if self.cloud == "gcp" and not cost_bills.TABLE.fullmatch(self.config.table):
            raise ValueError("The table must look like project.dataset.gcp_billing_export_resource_v1_…, the detailed usage cost export")
        if self.cloud == "gcp" and not cost_bills.LABEL.fullmatch(self.tag):
            raise ValueError("A label of Google has small letters, digits, - and _ only")
        _whole_secret(self.cloud, self.secret)
        return self


class SecretIn(BaseModel):
    secret: str = Field(min_length=1, max_length=20_000)


def _shown(bill: CostBill) -> Dict[str, Any]:
    return {"cost_bill_id": bill.cost_bill_id, "name": bill.name, "cloud": bill.cloud, "tag": bill.tag,
            "config": {k: v for k, v in bill.config.items() if k != "password_encrypted"}, "read_at": bill.read_at, "error": bill.error}


def _bill(db: Session, user: CurrentUser, bill_id: UUID) -> CostBill:
    bill = scoped(db.query(CostBill), CostBill, user).filter(CostBill.cost_bill_id == bill_id).first()
    if bill is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Bill not found")
    return bill


def _record(db: Session, user: CurrentUser, bill: CostBill, action: str) -> None:
    evidence.append(db, bank_id=bill.bank_id, actor=actor(user), kind="cost_bill_change", subject=str(bill.cost_bill_id),
                    body={"action": action, "name": bill.name, "cloud": bill.cloud})


@router.get("/transfers")
def transfers(days: int = Query(30, ge=1, le=365), db: Session = Depends(get_db),
              user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    """What moving data cost: per kind, per connection where a bill tells it, and the rest."""
    visible = scoped_part(db.query(Connection), Connection, user).filter(Connection.is_deleted.is_(False))
    return cost_transfers.report(db, user.bank_id, days, visible)


@router.get("/bills")
def bills(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return [_shown(b) for b in scoped(db.query(CostBill), CostBill, user).order_by(CostBill.name)]


@router.post("/bills", status_code=status.HTTP_201_CREATED)
def add_bill(body: BillIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """The first reading starts within a minute."""
    config = {k: v for k, v in body.config.model_dump().items() if v}
    bill = CostBill(bank_id=user.bank_id, name=body.name, cloud=body.cloud, tag=body.tag,
                    config={**config, "password_encrypted": encrypt_secret(body.secret.strip())})
    db.add(bill)
    try:
        db.flush()
    except IntegrityError:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail="There is already a bill with this name")
    _record(db, user, bill, "added")
    db.commit()
    db.refresh(bill)
    return _shown(bill)


@router.put("/bills/{bill_id}/secret")
def new_secret(bill_id: UUID, body: SecretIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """For a key or signature that ran out. What was read before stays."""
    bill = _bill(db, user, bill_id)
    try:
        _whole_secret(bill.cloud, body.secret)
    except ValueError as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    bill.config = {**bill.config, "password_encrypted": encrypt_secret(body.secret.strip())}
    bill.due_at = datetime.now(timezone.utc)
    _record(db, user, bill, "new secret")
    db.commit()
    return _shown(bill)


@router.post("/bills/{bill_id}/read", status_code=status.HTTP_202_ACCEPTED)
def read_now(bill_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    bill = _bill(db, user, bill_id)
    bill.due_at = datetime.now(timezone.utc)
    db.commit()
    return _shown(bill)


@router.delete("/bills/{bill_id}", status_code=status.HTTP_204_NO_CONTENT)
def remove_bill(bill_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    """Also removes what was read from it."""
    bill = _bill(db, user, bill_id)
    _record(db, user, bill, "removed")
    close_alert(db, bill.bank_id, cost_transfers.alert_key(bill_id), "The bill was removed")
    db.delete(bill)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
