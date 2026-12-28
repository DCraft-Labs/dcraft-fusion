"""Comparisons of copies with their source: by hand, by schedule, their history, and beside another tool."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, FastAPI, HTTPException, Query, Response, status
from pydantic import AwareDatetime, Field, model_validator
from redis.exceptions import RedisError
from sqlalchemy.orm import Session

from app.api.platform.deps import module_enabled, scoped, worker_token
from app.api.platform.privacy_internal import _running_job
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.connection import Connection, Stream
from app.models.platform import PlatformJob
from app.models.proofs import ProofRun, ProofSchedule
from app.models.source_destination import Destination, Source
from app.schemas.platform import Strict
from app.services.platform import privacy_proof, proof_history, proof_repair, proof_rows, proof_stream
from app.services.platform.privacy import owned
from app.services.platform.privacy_tables import stream_target, survey

router = APIRouter(dependencies=[Depends(module_enabled("privacy"))])
internal = APIRouter(dependencies=[Depends(worker_token)])
can_request = require_permission("privacy:request")
TIMES = ("timestamp", "timestamptz", "date")
NAME = Field(min_length=1, max_length=255, pattern=r"^[^\x00-\x1f]+$")


def attach(app: FastAPI) -> None:
    app.include_router(router, prefix="/api/v1/proofs", tags=["Proofs"])
    app.include_router(internal, prefix="/api/v1/internal", tags=["Proofs internal"])


class RecentIn(Strict):
    time_column: str = NAME
    hours: int = Field(ge=1, le=24 * 31)


class OtherIn(Strict):
    """A table that another tool fills from the same source."""

    destination_id: UUID
    schema_: str = Field(alias="schema", min_length=1, max_length=255, pattern=r"^[^\x00-\x1f]+$")
    table: str = NAME
    name: str = Field("", max_length=100)
    deleted_column: str = Field("", max_length=255)
    lag_minutes: int = Field(0, ge=0, le=60)


class CompareIn(Strict):
    connection_id: UUID
    table_ref: str = Field(min_length=3, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")
    recent: Optional[RecentIn] = None
    repair: bool = False
    other: Optional[OtherIn] = None

    @model_validator(mode="after")
    def _one_thing(self) -> "CompareIn":
        if self.repair and self.other:
            raise ValueError("Compare with another tool first, and load rows again in a comparison of its own")
        return self

    def options(self) -> Dict[str, Any]:
        return {"recent": self.recent.model_dump() if self.recent else None, "repair": self.repair,
                "other": self.other.model_dump(mode="json", by_alias=True) if self.other else None}


class ScheduleIn(CompareIn):
    every_hours: int = Field(ge=1, le=8760)
    first_at: Optional[AwareDatetime] = None  # none: in the next minute
    enabled: bool = True

    @model_validator(mode="after")
    def _no_gap(self) -> "ScheduleIn":
        if self.recent and self.recent.hours <= self.every_hours:
            raise ValueError("Look back further than the time between two comparisons. Otherwise changes between them are never compared")
        return self


class SchedulePatch(Strict):
    enabled: bool


class RepairRow(Strict):
    key: Dict[str, Any]
    look: List[Any] = []
    delete: bool = False
    row: Optional[Dict[str, Any]] = None


class RepairIn(Strict):
    rows: List[RepairRow] = Field(max_length=1000)
    keys: List[str] = Field(min_length=1, max_length=100)
    binary: List[str] = []
    epoch: int = Field(0, ge=0)
    pos: List[int] = Field(min_length=3, max_length=3)


def _refused(exc: Exception) -> HTTPException:
    return HTTPException(status.HTTP_409_CONFLICT, detail=str(exc))


def _names(db: Session, connection_ids: List[Optional[UUID]]) -> Dict[UUID, Dict[str, Any]]:
    rows = (db.query(Connection, Destination).join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Connection.connection_id.in_([i for i in connection_ids if i])))
    return {c.connection_id: {"connection_name": c.connection_name, "copy_kind": privacy_proof.kind_of(d), "copy_name": d.destination_name} for c, d in rows}


def _run_out(run: ProofRun, names: Dict[UUID, Dict[str, Any]], job: Optional[PlatformJob] = None) -> Dict[str, Any]:
    return {"proof_run_id": run.proof_run_id, "proof_schedule_id": run.proof_schedule_id, "connection_id": run.connection_id, "table_ref": run.table_ref,
            "verdict": run.verdict, "status": job.status if job is not None and run.verdict is None else ("finished" if run.verdict else "queued"),
            "reason": run.reason, "counts": run.counts, "options": run.options, "started_at": run.started_at, "finished_at": run.finished_at,
            **names.get(run.connection_id, {"connection_name": None, "copy_kind": None, "copy_name": None})}


def _schedule_out(row: ProofSchedule, names: Dict[UUID, Dict[str, Any]], last: Optional[ProofRun]) -> Dict[str, Any]:
    return {"proof_schedule_id": row.proof_schedule_id, "connection_id": row.connection_id, "table_ref": row.table_ref, "options": row.options,
            "every_hours": row.every_hours, "next_at": row.next_at, "enabled": row.enabled,
            "last": {"proof_run_id": last.proof_run_id, "verdict": last.verdict, "reason": last.reason, "finished_at": last.finished_at} if last else None,
            **names.get(row.connection_id, {"connection_name": None, "copy_kind": None, "copy_name": None})}


@router.get("/tables")
def tables(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    """Every copy, and why one cannot be compared or loaded again."""
    known, out = survey(db, user.bank_id), []
    rows = (owned(db.query(Stream, Connection, Destination, Source), Connection, user.bank_id)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id).join(Source, Source.source_id == Connection.source_id)
            .filter(Connection.is_deleted.is_(False), Destination.is_deleted.is_(False), Stream.is_enabled.is_(True), Connection.status != "draft"))
    for stream, conn, dest, source in rows:
        ref, why, no_repair = stream_target(stream, dest), None, None
        try:
            privacy_proof.check(db, user.bank_id, ref, conn.connection_id, known)
            try:
                proof_repair.check(db, conn.connection_id, ref)
            except privacy_proof.CannotProve as exc:
                no_repair = str(exc)
        except privacy_proof.CannotProve as exc:
            why = str(exc)
        schema = privacy_proof.newest_schema(db, conn.connection_id, stream)
        engine = privacy_proof.ENGINES.get(privacy_proof.source_kind(source))
        out.append({"table_ref": ref, "connection_id": conn.connection_id, "connection_name": conn.connection_name, "source_kind": privacy_proof.source_kind(source),
                    "copy_kind": privacy_proof.kind_of(dest), "copy_name": dest.destination_name, "why_not": why, "why_no_repair": no_repair,
                    "read_whole": engine in (None, "mongodb"),  # also when only the last hours are compared
                    "time_columns": [c["name"] for c in (schema.columns if schema else None) or [] if c.get("type") in TIMES]
                    if privacy_proof.kind_of(dest) not in privacy_proof.VECTORS else []})
    return sorted(out, key=lambda t: (t["table_ref"], t["connection_name"]))


@router.get("/places")
def places(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    """Destinations in which another tool may keep its copy."""
    rows = owned(db.query(Destination), Destination, user.bank_id).filter(Destination.is_deleted.is_(False)).order_by(Destination.destination_name)
    return [{"destination_id": d.destination_id, "name": d.destination_name, "kind": privacy_proof.kind_of(d)} for d in rows
            if privacy_proof.kind_of(d) in privacy_proof.COPIES and privacy_proof.kind_of(d) not in privacy_proof.VECTORS]


@router.post("/runs", status_code=status.HTTP_202_ACCEPTED)
def compare(body: CompareIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    try:
        job = privacy_proof.queue(db, user.bank_id, body.table_ref.lower(), body.connection_id, body.options(), user_id=user.user_id)
    except privacy_proof.CannotProve as exc:
        raise _refused(exc)
    db.commit()
    run = db.query(ProofRun).filter(ProofRun.job_id == job.job_id).one()
    return _run_out(run, _names(db, [run.connection_id]), job)


@router.get("/runs")
def runs(table_ref: Optional[str] = None, connection_id: Optional[UUID] = None, limit: int = Query(100, ge=1, le=1000),
         db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    query = scoped(db.query(ProofRun, PlatformJob).outerjoin(PlatformJob, PlatformJob.job_id == ProofRun.job_id), ProofRun, user)
    if table_ref:
        query = query.filter(ProofRun.table_ref == table_ref.lower())
    if connection_id:
        query = query.filter(ProofRun.connection_id == connection_id)
    found = query.order_by(ProofRun.started_at.desc()).limit(limit).all()
    names = _names(db, [r.connection_id for r, _ in found])
    return [_run_out(r, names, j) for r, j in found]


@router.get("/runs/{run_id}")
def one_run(run_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    """With everything the comparison said. ``result`` is empty once the job was deleted."""
    run = scoped(db.query(ProofRun), ProofRun, user).filter(ProofRun.proof_run_id == run_id).first()
    if run is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    job = db.get(PlatformJob, run.job_id) if run.job_id else None
    result = (job.result or None) if job is not None else None
    beside = (result or {}).get("beside")
    if beside and beside.get("other"):  # both sides are judged by the same rule
        beside = {**beside, "verdict": proof_history.judge({**beside["other"], "repair": None})._asdict()}
        result = {**result, "beside": beside}
    return {**_run_out(run, _names(db, [run.connection_id]), job), "result": result}


@router.get("/schedules")
def schedules(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    rows = scoped(db.query(ProofSchedule), ProofSchedule, user).order_by(ProofSchedule.table_ref, ProofSchedule.created_at).all()
    names, last = _names(db, [r.connection_id for r in rows]), proof_history.last_runs(db, [r.proof_schedule_id for r in rows])
    return [_schedule_out(r, names, last.get(r.proof_schedule_id)) for r in rows]


@router.post("/schedules", status_code=status.HTTP_201_CREATED)
def add_schedule(body: ScheduleIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    ref, options = body.table_ref.lower(), {k: v for k, v in body.options().items() if v}
    try:
        privacy_proof.check(db, user.bank_id, ref, body.connection_id)
        if body.repair:
            proof_repair.check(db, body.connection_id, ref)
        if body.other:
            privacy_proof._other(db, user.bank_id, options["other"])
    except privacy_proof.CannotProve as exc:
        raise _refused(exc)
    now = datetime.now(timezone.utc)
    if body.first_at and body.first_at > now + timedelta(days=366):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The first time is more than a year away")
    row = ProofSchedule(bank_id=user.bank_id, connection_id=body.connection_id, table_ref=ref, options=options, every_hours=body.every_hours,
                        next_at=max(body.first_at, now) if body.first_at else now, enabled=body.enabled, created_by=user.user_id)
    db.add(row)
    db.commit()
    return _schedule_out(row, _names(db, [row.connection_id]), None)


def _schedule(db: Session, schedule_id: UUID, user: CurrentUser) -> ProofSchedule:
    row = scoped(db.query(ProofSchedule), ProofSchedule, user).filter(ProofSchedule.proof_schedule_id == schedule_id).with_for_update().first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


@router.patch("/schedules/{schedule_id}")
def switch_schedule(schedule_id: UUID, body: SchedulePatch, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Dict[str, Any]:
    row = _schedule(db, schedule_id, user)
    row.enabled = body.enabled
    db.commit()
    return _schedule_out(row, _names(db, [row.connection_id]), proof_history.last_runs(db, [row.proof_schedule_id]).get(row.proof_schedule_id))


@router.delete("/schedules/{schedule_id}", status_code=status.HTTP_204_NO_CONTENT)
def delete_schedule(schedule_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_request)) -> Response:
    """Its history stays."""
    db.delete(_schedule(db, schedule_id, user))
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


# ── For lakeops ─────────────────────────────────────────────────────────────
@internal.post("/proofs/round")
def do_round(db: Session = Depends(get_db)) -> Dict[str, int]:
    return proof_history.round_(db)


@internal.get("/privacy/jobs/{job_id}/position")
def get_position(job_id: UUID, attempt: int = Query(ge=1), entry: Optional[str] = Query(None, pattern=r"^\d+-\d+$"),
                 db: Session = Depends(get_db)) -> Dict[str, Any]:
    job = _running_job(db, job_id, attempt, (privacy_proof.KIND,))
    try:
        return proof_stream.position(db, job, entry)
    except privacy_proof.CannotProve as exc:
        raise _refused(exc)
    except (RedisError, ValueError):
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="The writer's position cannot be read")


@internal.post("/privacy/jobs/{job_id}/repair")
def repair(job_id: UUID, body: RepairIn, attempt: int = Query(ge=1), db: Session = Depends(get_db)) -> Dict[str, Any]:
    job = _running_job(db, job_id, attempt, (privacy_proof.KIND,))
    try:
        entry, sent = proof_repair.send(db, job, [r.model_dump() for r in body.rows], body.keys, body.binary, body.epoch, body.pos)
    except (privacy_proof.CannotProve, proof_rows.NoRows) as exc:
        raise _refused(exc)
    except RedisError:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="The rows were not stored in the queue of the writer")
    return {"entry": entry, "sent": sent}
