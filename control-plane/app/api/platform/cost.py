"""Query cost firewall (#1). Routes: contract/api.md."""
from __future__ import annotations

from datetime import date, datetime, timedelta, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from fastapi.responses import JSONResponse
from pydantic import BaseModel, Field
from sqlalchemy import cast, func, tuple_
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session
from sqlalchemy.types import Date

from app.api.platform.deps import module_enabled, scoped, worker_token
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.cost_watch import CostStop
from app.models.platform import CostSpend, LakeTableStat, ModuleSetting, Policy, QueryDecision, WarehouseQuery
from app.models.source_destination import Destination
from app.schemas.platform import JobOut
from app.services.platform import cost_imports, cost_policyd, cost_waste

router = APIRouter(dependencies=[Depends(module_enabled("cost"))])
internal_router = APIRouter(dependencies=[Depends(worker_token)])

PARTITION_PAGE = 25  # tables; each can have 2,000 partitions

Days = Query(30, ge=1, le=365)


def _since(days: int) -> datetime:
    return datetime.now(timezone.utc) - timedelta(days=days)


@router.get("/summary")
def summary(days: int = Days, db: Session = Depends(get_db),
            user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    q, d, since = WarehouseQuery, QueryDecision, _since(days)
    day = cast(func.timezone("UTC", q.started_at), Date)
    by_day = (scoped(db.query(day.label("day"), func.sum(q.cost_usd), func.sum(q.waste_usd), func.count()), q, user)
              .filter(q.started_at >= since).group_by(day).order_by(day).all())
    denied = dict(scoped(db.query(d.mode, func.sum(d.count)), d, user)
                  .filter(d.module == "cost", d.decision == "deny", d.minute >= since).group_by(d.mode).all())
    kept = (scoped(db.query(func.sum(d.estimated_usd)), d, user)
            .filter(d.module == "cost", d.decision == "deny", d.mode == "enforce", d.minute >= since).scalar())
    stopped = scoped(db.query(func.count()).select_from(CostStop), CostStop, user).filter(
        CostStop.state == "stopped", CostStop.found_at >= since).scalar()
    gate = (scoped(db.query(func.sum(CostSpend.queries), func.sum(CostSpend.unestimated), func.sum(CostSpend.usd)),
                   CostSpend, user)
            # "rule:" accounts add up a shared budget; the same queries are in the callers' own accounts.
            .filter(CostSpend.day >= since.date(), CostSpend.subject.notlike("rule:%"),
                    CostSpend.engine.notlike("model:%")).one())
    return {
        "spend_usd": sum(r[1] or 0 for r in by_day), "waste_usd": sum(r[2] or 0 for r in by_day),
        "queries": sum(r[3] for r in by_day),
        "blocked": int(denied.get("enforce") or 0), "would_block": int(denied.get("watch") or 0),
        # Of refused queries only, and only where the cost could be estimated. What a stopped query
        # would still have cost is not known.
        "blocked_estimated_usd": float(kept or 0), "stopped": stopped,
        "by_day": [{"day": r[0].isoformat(), "spend_usd": r[1] or 0, "waste_usd": r[2] or 0} for r in by_day],
        # What passed the SQL gateway. Imported history above is a separate count of real cost.
        "gateway": {"queries": int(gate[0] or 0), "not_estimated": int(gate[1] or 0),
                    "estimated_usd": float(gate[2] or 0)},
    }


@router.get("/waste")
def waste(days: int = Days, db: Session = Depends(get_db),
          user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return cost_waste.report(db, user.bank_id, days)


class ImportIn(BaseModel):
    engine: Literal["snowflake", "databricks", "bigquery", "redshift", "redshift_serverless", "trino"]
    destination_id: UUID
    days: int = Field(30, ge=1, le=365)


@router.post("/imports", response_model=JobOut, status_code=status.HTTP_202_ACCEPTED)
def start_import(body: ImportIn, db: Session = Depends(get_db),
                 user: CurrentUser = Depends(require_permission("platform:write"))):
    found = (scoped(db.query(Destination.destination_id), Destination, user)
             .filter(Destination.destination_id == body.destination_id, Destination.is_deleted.is_(False)).first())
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Destination not found")
    job = cost_imports.queue(db, user.bank_id, body.destination_id, body.engine, body.days)
    if job is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="An import from this destination is already running")
    db.commit()
    return job


@router.get("/decisions", dependencies=[Depends(require_permission("platform:write"))])
def decisions(days: int = Query(7, ge=1, le=90), db: Session = Depends(get_db),
              user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    d = QueryDecision
    rows = (scoped(db.query(d, Policy.name), d, user).outerjoin(Policy, Policy.policy_id == d.policy_id)
            .filter(d.module == "cost", d.minute >= _since(days)).order_by(d.minute.desc()).limit(1000).all())
    return [{"minute": r.minute, "policy_id": r.policy_id, "policy_name": name, "subject": r.subject,
             "decision": r.decision, "mode": r.mode, "count": r.count, "estimated_usd": r.estimated_usd}
            for r, name in rows]


class EstimateIn(BaseModel):
    sql: str = Field(min_length=1, max_length=1_000_000)
    engine: str = Field(min_length=1, max_length=30)


@router.post("/estimate")
def estimate(body: EstimateIn, user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    try:
        return cost_policyd.estimate(user.bank_id, body.engine, body.sql)
    except cost_policyd.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))


# ── For policyd ─────────────────────────────────────────────────────────────
class SpendRow(BaseModel):
    day: date
    subject: str = Field(max_length=255)
    engine: str = Field(max_length=100)
    usd: float = Field(ge=0)
    queries: int = Field(ge=0)
    unestimated: int = Field(ge=0)


class SpendIn(BaseModel):
    bank_id: Optional[UUID] = None
    instance: str = Field(min_length=1, max_length=64)
    day: date
    rows: List[SpendRow]
    month: bool = False  # also send the earlier days of this month


@internal_router.post("/spend")
def share_spend(body: SpendIn, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Store the day totals of one policyd copy and return the sum of all the others."""
    s = CostSpend
    if body.rows:
        statement = insert(s).values([{**r.model_dump(), "bank_id": body.bank_id, "instance": body.instance}
                                      for r in body.rows])
        db.execute(statement.on_conflict_do_update(
            index_elements=[func.coalesce(s.bank_id, cost_waste.NO_BANK_ID), s.day, s.subject, s.engine, s.instance],
            set_={c: statement.excluded[c] for c in ("usd", "queries", "unestimated")}))
        db.commit()
    others = (cost_waste.owned(db.query(s.subject, s.engine, func.sum(s.usd)), s, body.bank_id)
              .filter(s.day == body.day, s.instance != body.instance).group_by(s.subject, s.engine).all())
    earlier = (cost_waste.owned(db.query(s.subject, s.engine, func.sum(s.usd)), s, body.bank_id)
               .filter(s.day >= body.day.replace(day=1), s.day < body.day).group_by(s.subject, s.engine).all()
               if body.month else [])

    def rows(found):
        return [{"day": body.day, "subject": r[0], "engine": r[1], "usd": r[2]} for r in found]

    return {"others": rows(others), "earlier": rows(earlier)}


@internal_router.get("/partitions")
def partition_sizes(bank_id: Optional[UUID] = None, since: Optional[datetime] = None, after: Optional[UUID] = None,
                    db: Session = Depends(get_db)) -> JSONResponse:
    """Partition sizes of the tables measured since then, oldest first, one page at a time.

    They are not in the policy bundle, because that is rebuilt every few seconds for each policyd."""
    t, m = LakeTableStat, ModuleSetting
    if cost_waste.owned(db.query(m.module), m, bank_id).filter(m.module == "cost", m.enabled.is_(True)).first() is None:
        return JSONResponse({"tables": [], "next": None})
    q = (cost_waste.owned(db.query(t.lake_table_stat_id, t.table_ref, t.measured_at, t.partitions,
                                   t.partitions_complete), t, bank_id)
         .filter(func.jsonb_array_length(t.partition_columns) > 0))
    if since and after:
        q = q.filter(tuple_(t.measured_at, t.lake_table_stat_id) > tuple_(since, after))
    elif since:
        q = q.filter(t.measured_at >= since)
    rows = q.order_by(t.measured_at, t.lake_table_stat_id).limit(PARTITION_PAGE + 1).all()
    page = rows[:PARTITION_PAGE]
    # JSONResponse as is: FastAPI's own encoder would walk through every value first.
    return JSONResponse({
        "tables": [{"table_ref": r.table_ref, "measured_at": r.measured_at.isoformat(), "partitions": r.partitions,
                    "partitions_complete": r.partitions_complete} for r in page],
        "next": {"since": page[-1].measured_at.isoformat(), "after": str(page[-1].lake_table_stat_id)}
        if len(rows) > PARTITION_PAGE else None,
    })
