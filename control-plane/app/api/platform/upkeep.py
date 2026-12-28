"""Iceberg upkeep (#7). Routes: contract/api.md."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel
from sqlalchemy.orm import Session

from app.api.platform import upkeep_cold as cold_routes, upkeep_history, upkeep_places as places, upkeep_retention
from app.api.platform.deps import actor, module_enabled, scoped
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.platform import LakeTableStat, PlatformJob
from app.schemas.platform import JobOut, Strict, UpkeepSettings
from app.services.platform import evidence, upkeep_catalogs as catalogs
from app.services.platform import upkeep_facts as facts, upkeep_scheduler as scheduler

router = APIRouter(dependencies=[Depends(module_enabled("upkeep"))])
router.include_router(upkeep_retention.router)
router.include_router(upkeep_history.router)
router.include_router(cold_routes.router)
can_write = require_permission("platform:write")

HISTORY = 50
KINDS = ("measure", "compact", "expire", "remove_orphans", "upgrade_v3", "waste")


class LastJob(BaseModel):
    kind: str
    status: str
    finished_at: Optional[datetime]


class TableOut(BaseModel):
    table_ref: str
    destination_id: Optional[UUID]
    format_version: Optional[int] = None
    row_count: Optional[int] = None
    total_bytes: Optional[int] = None
    data_files: Optional[int] = None
    small_files: Optional[int] = None
    delete_files: Optional[int] = None
    snapshots: Optional[int] = None
    health: Optional[str] = None  # empty until the first measurement
    reasons: List[str] = []
    measured_at: Optional[datetime] = None
    last_job: Optional[LastJob] = None


class HistoryOut(LastJob):
    job_id: UUID
    result: Dict[str, Any]
    error: Optional[str] = None


class TableDetail(TableOut):
    settings: Optional[UpkeepSettings] = None  # empty: no rule, so only the number of versions is limited
    guard_snapshots: int = 0  # that limit; 0: none
    catalog: Optional[str] = None
    refused: Dict[str, str] = {}  # jobs that cannot run on this table, and why
    columns: List[str] = []  # by which files can be sorted
    sort_proposal: Optional[Dict[str, Any]] = None
    waste: Optional[Dict[str, Any]] = None  # empty until the files were counted
    history: List[HistoryOut] = []


class RunIn(Strict):
    kind: Literal["measure", "compact", "expire", "remove_orphans", "upgrade_v3", "waste"]
    confirm: bool = False


class SummaryOut(BaseModel):
    tables: int
    good: int
    needs_work: int
    bad: int
    bytes_total: int
    files_removed_30d: int
    bytes_freed_30d: int


def _jobs(db: Session, user: CurrentUser):
    return scoped(db.query(PlatformJob), PlatformJob, user).filter(PlatformJob.module == "upkeep")


def _describe(ref: str, place: Dict[str, Any], stat: Optional[LakeTableStat],
              last: Optional[PlatformJob]) -> Dict[str, Any]:
    out: Dict[str, Any] = {"table_ref": ref, "destination_id": place["destination_id"]}
    if stat is not None:
        for name in ("format_version", "row_count", "total_bytes", "data_files", "small_files", "delete_files",
                     "snapshots", "measured_at"):
            out[name] = getattr(stat, name)
    out["health"], reasons = scheduler.assess(stat)
    settings = scheduler.settings_of(place["rule"])
    if settings is None or not settings.enabled:
        reasons = reasons + ["Automatic upkeep is off for this table"]
    if last is not None:
        out["last_job"] = LastJob(kind=last.kind, status=last.status, finished_at=last.finished_at)
        if last.status == "failed":
            reasons = reasons + [f"The last job ({last.kind}) failed"]
    out["reasons"] = reasons
    return out


@router.get("/tables", response_model=List[TableOut])
def list_tables(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    stats = {(s.destination_id, s.table_ref): s for s in scoped(db.query(LakeTableStat), LakeTableStat, user)}
    last = {(j.destination_id, j.table_ref): j for j in _jobs(db, user)
            .distinct(PlatformJob.destination_id, PlatformJob.table_ref)
            .order_by(PlatformJob.destination_id, PlatformJob.table_ref, PlatformJob.created_at.desc())}
    out = []
    for ref, place in sorted(places.every(db, user).items()):
        spot = (place["destination_id"], ref)
        out.append(_describe(ref, place, stats.get(spot), last.get(spot)))
    return out


@router.get("/tables/{table_ref}", response_model=TableDetail)
def get_table(table_ref: str, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    ref, place = places.find(db, user, table_ref)
    stat = scoped(db.query(LakeTableStat), LakeTableStat, user).filter(
        LakeTableStat.table_ref == ref, LakeTableStat.destination_id == place["destination_id"]).first()
    history = (_jobs(db, user).filter(PlatformJob.table_ref == ref,
                                      PlatformJob.destination_id == place["destination_id"])
               .order_by(PlatformJob.created_at.desc()).limit(HISTORY).all())
    known, options = facts.find(db, user.bank_id, place["destination_id"], ref), facts.options(db, user.bank_id)
    saving = facts.merge_saving(db, user.bank_id, place["destination_id"], ref) if known and known.waste_at else None
    described = _describe(ref, place, stat, history[0] if history else None)
    described["reasons"] = described["reasons"] + (known.notes if known else [])
    catalog, refused = _refused(db, user, place, stat)
    return {**described, "settings": scheduler.settings_of(place["rule"]),
            "guard_snapshots": 0 if catalog in (None, "nessie") or catalogs.refusal(catalog, "expire") else options["guard_snapshots"],
            "catalog": catalogs.CATALOGS[catalog].label if catalog else None, "refused": refused,
            "columns": [c["name"] for c in (known.columns if known else []) if c.get("sortable")],
            "sort_proposal": facts.proposal(db, user.bank_id, known, stat), "waste": facts.waste(known, saving, options),
            "history": [HistoryOut(job_id=j.job_id, kind=j.kind, status=j.status, finished_at=j.finished_at,
                                   result=j.result or {}, error=j.error) for j in history]}


def _refused(db: Session, user: CurrentUser, place: Dict[str, Any],
             stat: Optional[LakeTableStat]) -> tuple[Optional[str], Dict[str, str]]:
    """The table's catalog, and the jobs that cannot run in it with the reason for each."""
    try:
        lake = places.lake(db, user, place)
    except HTTPException as exc:
        return None, {kind: str(exc.detail) for kind in KINDS}
    out = {kind: reason for kind in KINDS if (reason := catalogs.refusal(lake["catalog"], kind))}
    if lake["max_format_version"] < 3:
        out.setdefault("upgrade_v3", _stays_v2(lake["catalog"]))
    elif stat is not None and (stat.format_version or 0) >= 3:
        out.setdefault("upgrade_v3", "The table is in format 3 already")
    return lake["catalog"], out


def _stays_v2(catalog: str) -> str:
    return (f"Tables in this {catalogs.CATALOGS[catalog].label} catalog must stay in format 2: the catalog or one of the "
            "readers named in the destination needs it")


@router.post("/tables/{table_ref}/run", response_model=JobOut, status_code=status.HTTP_202_ACCEPTED)
def run(table_ref: str, body: RunIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    ref, place = places.find(db, user, table_ref)
    lake = places.lake(db, user, place)
    refusal = catalogs.refusal(lake["catalog"], body.kind)
    if refusal:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=refusal)
    if body.kind == "upgrade_v3":
        if lake["max_format_version"] < 3:
            raise HTTPException(status.HTTP_409_CONFLICT,
                                detail=_stays_v2(lake["catalog"]))
        if not body.confirm:
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY,
                                detail="The upgrade to format 3 cannot be undone. Send confirm: true to start it")
    settings = scheduler.settings_of(place["rule"]) or UpkeepSettings()
    more = {"look_at_classes": True} if body.kind == "compact" else None
    job = scheduler.enqueue(db, kind=body.kind, bank_id=user.bank_id, table_ref=ref, place=place, settings=settings,
                            priority=50, more=more)
    if job is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This job is already waiting or running")
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="upkeep_run", subject=ref,
                    body={"job_id": str(job.job_id), "job_kind": body.kind})
    db.commit()
    db.refresh(job)
    return job


@router.get("/summary", response_model=SummaryOut)
def summary(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    known = places.every(db, user)
    out = {"tables": len(known), "good": 0, "needs_work": 0, "bad": 0, "bytes_total": 0}
    for stat in scoped(db.query(LakeTableStat), LakeTableStat, user):
        if known[stat.table_ref]["destination_id"] != stat.destination_id:
            continue  # the table has moved to another destination
        out[scheduler.assess(stat)[0]] += 1
        out["bytes_total"] += stat.total_bytes or 0
    since = datetime.now(timezone.utc) - timedelta(days=30)
    results = [r or {} for (r,) in _jobs(db, user)
               .filter(PlatformJob.kind.in_(("expire", "remove_orphans")), PlatformJob.finished_at >= since)
               .with_entities(PlatformJob.result)]
    out["files_removed_30d"] = sum(int(r.get("files_removed") or 0) for r in results)
    out["bytes_freed_30d"] = sum(int(r.get("bytes_freed") or 0) for r in results)
    return out
