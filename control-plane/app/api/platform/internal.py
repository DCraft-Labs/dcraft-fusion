"""Routes for the Go services ``lakeops`` and ``policyd``. Not for browsers."""
from __future__ import annotations

from typing import Any, Dict, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, Header, HTTPException, Response, status
from sqlalchemy import String, cast
from sqlalchemy.orm import Session

from app.api.platform.deps import worker_token
from app.database import get_db
from app.models.platform import PlatformJob, QueryDecision
from app.schemas.platform import DecisionsIn, EvidenceIn, JobClaimed, JobClaimIn, JobFinishIn, JobRenewIn
from app.services.platform import evidence, jobs, policy_bundle

router = APIRouter(dependencies=[Depends(worker_token)])
SERVICES_WRITE = {"erasure", "query_decision"}
ERASING_STEPS = {"rows_removed", "snapshots_expired", "files_deleted"}  # platform-go/internal/erase


@router.get("/policy-bundle")
def get_policy_bundle(response: Response, bank_id: Optional[UUID] = None,
                      if_none_match: Optional[str] = Header(None), db: Session = Depends(get_db)):
    bundle = policy_bundle.build(db, bank_id)
    if if_none_match and if_none_match.strip('"') == bundle["etag"]:
        return Response(status_code=status.HTTP_304_NOT_MODIFIED)
    response.headers["ETag"] = f'"{bundle["etag"]}"'
    return bundle


@router.post("/jobs/claim", response_model=Optional[JobClaimed])
def claim_job(body: JobClaimIn, db: Session = Depends(get_db)):
    job = jobs.claim(db, worker=body.worker, kinds=body.kinds, lease_seconds=body.lease_seconds)
    if job is None:
        return None
    return JobClaimed(job_id=job.job_id, module=job.module, kind=job.kind, bank_id=job.bank_id,
                      connection_id=job.connection_id, destination_id=job.destination_id,
                      table_ref=job.table_ref, payload=job.payload, attempt=job.attempts,
                      lease_until=job.lease_until)


@router.post("/jobs/{job_id}/renew")
def renew_job(job_id: UUID, body: JobRenewIn, db: Session = Depends(get_db)) -> Dict[str, Any]:
    try:
        return {"lease_until": jobs.renew(db, job_id, worker=body.worker, attempt=body.attempt,
                                          lease_seconds=body.lease_seconds)}
    except jobs.StaleLease:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This job belongs to another attempt")


@router.post("/jobs/{job_id}/finish")
def finish_job(job_id: UUID, body: JobFinishIn, db: Session = Depends(get_db)) -> Dict[str, Any]:
    try:
        job = jobs.finish(db, job_id, worker=body.worker, attempt=body.attempt, ok=body.ok,
                          result=body.result, error=body.error, retry=body.retry)
    except jobs.StaleLease:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This job belongs to another attempt")
    if job.status in ("succeeded", "failed"):
        evidence.append(db, bank_id=job.bank_id, actor=f"service:{body.worker}", kind=f"job.{job.kind}"[:40],
                        subject=job.table_ref or str(job.job_id),
                        # "keep": record ids in another vendor, of a person who is being erased. The ledger is for ever.
                        body={"job_id": str(job.job_id), "status": job.status, "result": {k: v for k, v in (job.result or {}).items() if k != "keep"}})
    db.commit()
    return {"status": job.status}


@router.post("/evidence", status_code=status.HTTP_201_CREATED)
def add_evidence(body: EvidenceIn, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """What the services themselves write down. What people do is written by the control plane, which knows who they are:
    a caller here can neither name a person as the one who did something nor use the kinds of those entries."""
    if body.kind not in SERVICES_WRITE:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="A service may not write this kind of entry")
    if body.kind == "erasure":
        job_id = body.body.get("job_id")
        job = db.query(PlatformJob).filter(cast(PlatformJob.job_id, String) == str(job_id)).first()
        if body.body.get("action") not in ERASING_STEPS or job is None or job.bank_id != body.bank_id or job.module != "privacy":
            raise HTTPException(status.HTTP_403_FORBIDDEN, detail="A service may only write down the steps of an erasure that it works on")
    actor = body.actor if body.actor.startswith("service:") else f"service:{body.actor}"[:255]
    row = evidence.append(db, bank_id=body.bank_id, actor=actor, kind=body.kind,
                          subject=body.subject, body=body.body)
    result = {"seq": row.seq, "hash": row.hash}
    db.commit()
    return result


@router.post("/decisions", status_code=status.HTTP_204_NO_CONTENT)
def add_decisions(body: DecisionsIn, db: Session = Depends(get_db)) -> Response:
    db.add_all(QueryDecision(bank_id=body.bank_id, **d.model_dump()) for d in body.decisions)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
