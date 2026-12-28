"""How much of this product each customer uses. No prices, and nothing is sent anywhere."""
from __future__ import annotations

import json
from datetime import date, datetime, timezone
from typing import Any, Dict, List

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform.deps import actor
from app.auth.dependencies import CurrentUser, get_current_superuser, get_current_user
from app.database import get_db
from app.models.usage import UsageReport
from app.services.platform import usage

router = APIRouter()


def reader(user: CurrentUser = Depends(get_current_user)) -> CurrentUser:
    """A superuser sees every customer. An account of a part of a customer sees nothing, because the numbers are of the whole."""
    if not user.is_superuser and (user.bank_id is None or user.sub_tenant_id is not None):
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="Only accounts of the whole customer may see its usage")
    return user


def _reports(db: Session, user: CurrentUser):
    rows = db.query(UsageReport)
    return rows if user.is_superuser else rows.filter(UsageReport.is_everyone.is_(False), UsageReport.bank_id == user.bank_id)


class Switch(BaseModel):
    on: bool = Field(description="Whether usage is counted")


@router.get("")
def now(db: Session = Depends(get_db), user: CurrentUser = Depends(reader)) -> Dict[str, Any]:
    """The current month so far, and the months that have a signed report."""
    at = usage.state(db)
    month = datetime.now(timezone.utc).date().replace(day=1)
    found = usage.customers(db, month)
    if not user.is_superuser:
        found = [c for c in found if c["customer_id"] == str(user.bank_id)]
    reports: List[Dict[str, Any]] = [
        {"month": f"{r.month:%Y-%m}", "created_at": r.created_at} for r in _reports(db, user).filter(
            UsageReport.is_everyone.is_(user.is_superuser)).order_by(UsageReport.month.desc())]
    return {"on": at.is_on, "since": at.since, "counted_at": at.counted_at, "month": f"{month:%Y-%m}", "customers": found, "reports": reports,
            "can_switch": user.is_superuser}


@router.put("/counting", status_code=status.HTTP_204_NO_CONTENT)
def set_counting(body: Switch, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_superuser)) -> Response:
    """For the whole installation. What was counted before stays."""
    usage.switch(db, body.on, actor(user))
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.get("/reports/{month}")
def report(month: str, db: Session = Depends(get_db), user: CurrentUser = Depends(reader)) -> Response:
    """The signed report as a file: of all customers for a superuser, else of the own one."""
    try:
        first = date.fromisoformat(f"{month}-01")
    except ValueError:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="Give the month as 2026-11")
    row = _reports(db, user).filter(UsageReport.month == first, UsageReport.is_everyone.is_(user.is_superuser)).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="There is no report for this month")
    return Response(json.dumps(row.document, ensure_ascii=False, indent=1), media_type="application/json",
                    headers={"Content-Disposition": f'attachment; filename="usage-{first:%Y-%m}.json"'})
