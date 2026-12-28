"""Privacy routes for ``lakeops`` and the Go sink. Not for browsers.

Two answers here are secret: the people to erase, and a source's password. Each is given
only to the worker that holds the running job it belongs to.
"""
from __future__ import annotations

from typing import Any, Dict, List
from uuid import UUID

from cryptography.fernet import InvalidToken
from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from pydantic import Field
from sqlalchemy.orm import Session

from app.api.platform.deps import worker_token
from app.database import get_db
from app.models.connection import Connection
from app.models.platform import ErasureRequest, PlatformJob
from app.schemas.platform import Strict
from app.services import keys
from app.services.platform import (
    privacy, privacy_again, privacy_copies, privacy_erasure, privacy_outside, privacy_proof, privacy_rounds, privacy_sealed, privacy_setup, privacy_steps,
    privacy_suppress,
)
from app.services.platform.privacy_models import EraseAgainRun
from app.utils.crypto import decrypt_secret

router = APIRouter(dependencies=[Depends(worker_token)])


class HeldItem(Strict):
    table_ref: str = Field(max_length=512)
    person_hash: str = Field(pattern=r"^[0-9a-f]{64}$")
    count: int = Field(ge=1)


class HeldIn(Strict):
    connection_id: UUID
    held: List[HeldItem] = Field(min_length=1, max_length=10000)


def _running_job(db: Session, job_id: UUID, attempt: int, kinds: tuple) -> PlatformJob:
    job = db.get(PlatformJob, job_id)
    if (job is None or job.kind not in kinds or job.status != "running" or job.attempts != attempt
            or job.lease_until is None or job.lease_until < privacy.now()):
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="This job is not running under this attempt")
    return job


@router.post("/advance")
def advance_erasures(db: Session = Depends(get_db)) -> Dict[str, int]:
    """Called every few seconds by ``lakeops``; moves every open erasure one step on and does what is due."""
    return privacy_rounds.run(db)


@router.get("/jobs/{job_id}/person")
def get_person(job_id: UUID, response: Response, attempt: int = Query(ge=1),
               db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Whom an erase or verify job is about. Nobody whom a legal hold protects by now is named."""
    response.headers["Cache-Control"] = "no-store"
    job = _running_job(db, job_id, attempt, (*privacy_steps.JOBS, *privacy_outside.JOBS))
    if job.kind in privacy_outside.JOBS:
        return privacy_setup.person_for(db, job)
    if job.payload.get(privacy_steps.RUN):
        found, column = _erased_before(db, job)
    else:
        found, column = _requested(db, job)
    by_hash = job.payload.get("by") == privacy_sealed.HASH
    if by_hash:
        found = [{"erasure_request_id": f["erasure_request_id"], "person": stored, "person_hash": privacy.person_hash(stored)}
                 for f in found for stored in privacy_sealed.as_stored(db, job.bank_id, f["hashes"])]
    return {"people": found, "person_key": column, "key_check": privacy.person_hash("key check"),
            "may_remove_refs": privacy.options(db, job.bank_id)["erase_may_remove_refs"],
            "column_may_be_missing": by_hash}  # no encrypted row was written yet


def _erased_before(db: Session, job: PlatformJob) -> tuple:
    run = db.get(EraseAgainRun, UUID(job.payload[privacy_steps.RUN]))
    entry = (run.plan.get("tables", {}).get(privacy_steps.entry_key(job))
             if run is not None and run.bank_id == job.bank_id and run.status in ("running", "verifying") else None)
    if entry is None:
        raise HTTPException(status.HTTP_410_GONE, detail="This run is no longer open")
    hashes = privacy_again.people(db, job.bank_id, job.table_ref)
    if not hashes:
        raise HTTPException(status.HTTP_423_LOCKED, detail="Legal holds now protect everyone who was erased from this table")
    by_hash = job.payload.get("by") == privacy_sealed.HASH
    return [{"erasure_request_id": str(run.erase_again_run_id), "person_hash": h,
             **({"hashes": privacy_sealed.later_hashes(db, job.bank_id, h)} if by_hash else {})} for h in hashes], entry["person_key"]


def _requested(db: Session, job: PlatformJob) -> tuple:
    found: List[Dict[str, Any]] = []
    column, held = None, False
    covered = {t.table_ref for t in privacy_erasure.covered_tables(db, job.bank_id)} if job.kind in privacy_steps.ERASING else set()
    ids = [UUID(i) for i in privacy_steps.request_ids(job)]
    for req in db.query(ErasureRequest).filter(ErasureRequest.erasure_request_id.in_(ids)).order_by(ErasureRequest.erasure_request_id):
        entry = (req.plan or {}).get("tables", {}).get(privacy_steps.entry_key(job))
        if req.bank_id != job.bank_id or not req.person_encrypted or req.status not in ("running", "verifying") or entry is None:
            continue
        if job.kind in privacy_steps.ERASING and privacy_erasure.held(db, req, covered):
            held = True
            continue
        if column not in (None, entry["person_key"]):  # the table rule changed between two requests; this one runs again alone
            continue
        column = entry["person_key"]
        try:
            person = decrypt_secret(req.person_encrypted)
        except InvalidToken:
            raise HTTPException(status.HTTP_409_CONFLICT, detail="ENCRYPTION_KEY changed since this request was made")
        found.append({"erasure_request_id": str(req.erasure_request_id), "person": person, "person_hash": req.person_hash,
                      **({"hashes": privacy_sealed.hashes_of(person)} if job.payload.get("by") == privacy_sealed.HASH else {})})
    if not found and held:
        raise HTTPException(status.HTTP_423_LOCKED, detail="A legal hold now forbids this erasure")
    if not found:
        raise HTTPException(status.HTTP_410_GONE, detail="The erasure request is no longer open")
    return found, column


@router.get("/jobs/{job_id}/copy")
def get_copy(job_id: UUID, response: Response, attempt: int = Query(ge=1),
             db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Where a copy outside the lake is, and the login for it."""
    response.headers["Cache-Control"] = "no-store"
    job = _running_job(db, job_id, attempt, (privacy_copies.ERASE_COPY, privacy_copies.VERIFY_COPY))
    try:
        return privacy_copies.place(db, job)
    except privacy_copies.NoPlace as exc:
        raise HTTPException(status.HTTP_410_GONE, detail=str(exc))
    except InvalidToken:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The login of the destination cannot be decrypted")


@router.get("/jobs/{job_id}/place")
def get_place(job_id: UUID, response: Response, attempt: int = Query(ge=1), db: Session = Depends(get_db)) -> Dict[str, Any]:
    """A system outside from which a person is erased, with the login for it."""
    response.headers["Cache-Control"] = "no-store"
    job = _running_job(db, job_id, attempt, (privacy_outside.CHECK, *privacy_outside.JOBS))
    return privacy_setup.place_for(db, job)


@router.get("/jobs/{job_id}/proof")
def get_proof_task(job_id: UUID, response: Response, attempt: int = Query(ge=1),
                   db: Session = Depends(get_db)) -> Dict[str, Any]:
    response.headers["Cache-Control"] = "no-store"
    job = _running_job(db, job_id, attempt, (privacy_proof.KIND,))
    try:
        return privacy_proof.task(db, job)
    except privacy_proof.CannotProve as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))
    except InvalidToken:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The source password cannot be decrypted")


def _connection(db: Session, connection_id: UUID) -> Connection:
    conn = db.get(Connection, connection_id)
    if conn is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    return conn


@router.get("/suppressed")
def get_suppressed(connection_id: UUID, reader: str = Query(min_length=1, max_length=255),
                   db: Session = Depends(get_db)) -> Dict[str, Any]:
    """People the sink of this connection must keep out, also while the module is switched off."""
    conn = _connection(db, connection_id)
    keys.require(db, conn.bank_id)  # no list, no writing: the writers keep the messages until the customer's key works again
    return privacy_suppress.list_for(db, conn, reader)


@router.post("/held", status_code=status.HTTP_204_NO_CONTENT)
def report_held(body: HeldIn, db: Session = Depends(get_db)) -> Response:
    conn = _connection(db, body.connection_id)
    for item in body.held:
        privacy_suppress.record_held(db, conn, item.table_ref, item.person_hash, item.count)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
