"""Starts comparisons that are due, keeps what came out of every one, and alerts when a copy is not right.

``lakeops`` calls ``round_`` every few seconds. Several may call it at once.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, NamedTuple, Optional
from uuid import UUID

from sqlalchemy import exists, select
from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.platform import ModuleSetting, PlatformJob
from app.models.proofs import ProofRun, ProofSchedule
from app.services.platform import access_alerts, privacy_proof

log = logging.getLogger(__name__)

DIFFERS, NOT_COMPARED = "proof_differs", "proof_not_compared"
COUNTS = ("source_rows", "lake_rows", "missing", "extra", "different", "duplicates", "unconfirmed", "not_judged", "misfit_rows", "suppressed_rows")
KINDS = (("missing", "missing"), ("extra", "too many"), ("different", "different"), ("duplicates", "there twice"))
AT_ONCE = 50
# The first is internal/proof/choice.go: the copy holds what the connection was asked for.
ON_PURPOSE = ("it is left out on purpose: the connection does not copy it", "it marks deleted rows")
SUMMED_UP = {"same": "The copy is right", "differs": "The copy differs", "repaired": "Rows differed and were loaded again",
             "uncertain": "Not certain", "partly": "Only partly compared", "failed": "Not compared"}


class Verdict(NamedTuple):
    verdict: str  # a key of SUMMED_UP
    reason: str


def _now() -> datetime:
    return datetime.now(timezone.utc)


def _differences(counts: Dict[str, Any]) -> int:
    return sum(int(counts.get(k) or 0) for k, _ in KINDS)


def _said(counts: Dict[str, Any]) -> str:
    return ", ".join(f"{int(counts[k]):,} {word}" for k, word in KINDS if counts.get(k))


def judge(result: Dict[str, Any]) -> Verdict:
    """"same" only when nothing was left out: every other case says what is not known."""
    found, repair = _differences(result), result.get("repair") or {}
    if found:
        said = f"Rows: {_said(result)}"
        if not repair:
            return Verdict("differs", said)
        if repair.get("left") or repair.get("reason"):
            return Verdict("differs", f"{said}. {repair.get('fixed', 0):,} were loaded again and are right now, {repair.get('left', 0):,} are not"
                                      + (f": {repair['reason']}" if repair.get("reason") else ""))
        if not (result.get("truncated") or result.get("unconfirmed")):
            left = _left_out(result)
            return Verdict("partly" if left else "repaired", f"{said}. All were loaded again and are right now" + (". Not compared: " + "; ".join(left) if left else ""))
        return Verdict("uncertain", f"{said}. Those were loaded again and are right now, but other rows could not be checked")
    if result.get("truncated") or result.get("unconfirmed"):
        return Verdict("uncertain", f"{int(result.get('unconfirmed') or 0):,} rows looked different and could not be confirmed"
                       if result.get("unconfirmed") else "The time was over before every row was compared")
    if result.get("since") and not result.get("source_rows") and not result.get("lake_rows"):
        return Verdict("partly", "No row has a time in these hours, so nothing was compared")
    left = _left_out(result)
    return Verdict("partly", "Nothing differs in what was compared. Not compared: " + "; ".join(left)) if left else Verdict("same", "")


def _left_out(result: Dict[str, Any]) -> List[str]:
    out = []
    columns = [c for c in result.get("columns_skipped") or [] if not str(c.get("column", "")).lower().startswith("_cdc_") and c.get("reason") not in ON_PURPOSE]
    if columns:
        out.append(f"{len(columns)} columns ({', '.join(str(c['column']) for c in columns[:5])}{', and others' if len(columns) > 5 else ''})")
    if result.get("fields_not_in_copy"):
        out.append(f"{int(result['fields_not_in_copy']):,} fields that the copy does not have")
    if result.get("not_judged"):
        out.append(f"{int(result['not_judged']):,} rows that the source may have forgotten")
    if result.get("copy") in privacy_proof.VECTORS and not result.get("versions_compared"):
        out.append("the text of the documents")
    return out


def round_(db: Session) -> Dict[str, int]:
    """Each part commits by itself. One that fails must not stop the other."""
    out: Dict[str, int] = {}
    for name, part in (("finished", finish), ("started", start_due)):
        try:
            out[name] = part(db)
        except Exception as exc:  # its text could hold a login
            db.rollback()
            log.error("proofs: %s failed: %s", name, type(exc).__name__)
            out[name] = -1
    return out


def finish(db: Session) -> int:
    """Takes over the outcome of jobs that have ended."""
    open_ = db.execute(select(ProofRun.proof_run_id, ProofRun.job_id).where(ProofRun.verdict.is_(None)).order_by(ProofRun.started_at).limit(500)).all()
    done = 0
    for run_id, job_id in open_:
        job = db.get(PlatformJob, job_id, populate_existing=True) if job_id else None
        if job is not None and job.status in ("queued", "running"):
            continue
        run = db.query(ProofRun).filter(ProofRun.proof_run_id == run_id, ProofRun.verdict.is_(None)).with_for_update(skip_locked=True).first()
        if run is None:
            db.rollback()
            continue
        _close(db, run, job)
        db.commit()
        done += 1
    return done


def _close(db: Session, run: ProofRun, job: Optional[PlatformJob]) -> None:
    result = (job.result or {}) if job is not None else {}
    if job is None:
        found = Verdict("failed", "The job was deleted before its outcome was kept")
    elif job.status != "succeeded":
        found = Verdict("failed", job.error or "The comparison was stopped")
    else:
        found = judge(result)
        if found.verdict == "differs" and (why := (run.options or {}).get("no_repair")):
            found = Verdict(found.verdict, f"{found.reason}. Nothing was loaded again: {why}")
    run.verdict, run.reason = found.verdict, found.reason[:4000] or None
    run.counts = {k: result[k] for k in COUNTS if isinstance(result.get(k), int)}
    if repair := result.get("repair"):
        run.counts = {**run.counts, "loaded_again": repair.get("sent", 0), "still_wrong": repair.get("left", 0)}
    run.finished_at = job.finished_at if job is not None and job.finished_at else _now()
    _alert(db, run)


def _alert(db: Session, run: ProofRun) -> None:
    conn = db.get(Connection, run.connection_id) if run.connection_id else None
    if conn is None or conn.is_deleted:
        return
    key, about = f"{run.connection_id}:{run.table_ref}", {"table_ref": run.table_ref, "proof_run_id": str(run.proof_run_id)}
    recent = bool((run.options or {}).get("recent"))
    mended = run.verdict == "repaired" or run.verdict == "partly" and bool((run.counts or {}).get("loaded_again"))
    if run.verdict == "differs" or mended:
        access_alerts.raise_(db, DIFFERS, key, connection=conn, severity="error" if run.verdict == "differs" else "warning",
                             title=f"{SUMMED_UP['repaired' if mended else 'differs']}: {run.table_ref}", message=f"{run.reason}.",
                             context={**about, "recent": recent})
    elif run.verdict in ("same", "partly"):
        # A look at the last hours cannot clear what a comparison of the whole table found.
        if not recent or access_alerts.context_of(db, DIFFERS, key).get("recent"):
            access_alerts.close(db, DIFFERS, key, "A later comparison found no difference")
    if run.verdict in ("failed", "uncertain"):
        if run.proof_schedule_id is not None:  # nobody is waiting for it
            access_alerts.raise_(db, NOT_COMPARED, key, connection=conn, severity="warning", title=f"A copy could not be checked: {run.table_ref}",
                                 message=run.reason or "", context=about)
    else:
        access_alerts.close(db, NOT_COMPARED, key, "A later comparison succeeded")


def start_due(db: Session) -> int:
    now = _now()
    switched_on = exists().where(ModuleSetting.module == "privacy", ModuleSetting.enabled.is_(True),
                                 ModuleSetting.bank_id.is_not_distinct_from(ProofSchedule.bank_id))
    due = [i for (i,) in db.query(ProofSchedule.proof_schedule_id).filter(ProofSchedule.enabled.is_(True), ProofSchedule.next_at <= now, switched_on)
           .order_by(ProofSchedule.next_at).limit(AT_ONCE)]
    started = 0
    for schedule_id in due:
        row = (db.query(ProofSchedule).filter(ProofSchedule.proof_schedule_id == schedule_id, ProofSchedule.next_at <= now, ProofSchedule.enabled.is_(True))
               .populate_existing().with_for_update(skip_locked=True).first())
        conn = db.get(Connection, row.connection_id) if row is not None else None
        if conn is None or conn.is_deleted:
            db.rollback()
            continue
        row.next_at = following(row.next_at, row.every_hours, now)
        if conn.status == "active":  # a paused copy is behind on purpose
            started += _start(db, row)
        db.commit()
    return started


def following(last: datetime, every_hours: int, now: datetime) -> datetime:
    """The next time in the same rhythm. Times that were missed are not made up for."""
    step = timedelta(hours=every_hours)
    return last + step * ((now - last) // step + 1)


def _start(db: Session, row: ProofSchedule) -> int:
    try:
        with db.begin_nested():
            privacy_proof.queue(db, row.bank_id, row.table_ref, row.connection_id, row.options, schedule_id=row.proof_schedule_id)
        return 1
    except privacy_proof.AlreadyRunning:  # that one is as good
        return 0
    except privacy_proof.CannotProve as exc:
        now = _now()
        run = ProofRun(bank_id=row.bank_id, proof_schedule_id=row.proof_schedule_id, connection_id=row.connection_id, table_ref=row.table_ref,
                       options=row.options, verdict="failed", reason=str(exc), started_at=now, finished_at=now)
        db.add(run)
        db.flush()
        _alert(db, run)
        return 0


def last_runs(db: Session, schedule_ids: List[UUID]) -> Dict[UUID, ProofRun]:
    rows = (db.query(ProofRun).filter(ProofRun.proof_schedule_id.in_(schedule_ids)).distinct(ProofRun.proof_schedule_id)
            .order_by(ProofRun.proof_schedule_id, ProofRun.started_at.desc()))
    return {r.proof_schedule_id: r for r in rows}
