"""AI access control (#5). Routes: contract/api.md."""
from __future__ import annotations

import json
from collections import defaultdict
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import Field, model_validator
from sqlalchemy import case, func
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped, worker_token
from app.auth.dependencies import CurrentUser, get_current_user, has_permission, require_permission
from app.database import get_db
from app.models.platform import Agent, Evidence, Finding, PlatformJob, Policy, QueryDecision, TableRule
from app.schemas.platform import JobOut, Strict
from app.services.platform import access_findings, access_report, access_scans, access_tags, evidence, policyd
from app.services.platform import upkeep_destinations as destinations

enabled = module_enabled("access")
router = APIRouter(dependencies=[Depends(enabled)])
internal = APIRouter(dependencies=[Depends(worker_token)])  # for lakeops
can_write = require_permission("platform:write")
TABLE = r"^[^.\s]+\.[^.\s]+$"


class ScanIn(Strict):
    table_ref: str = Field(min_length=3, max_length=512, pattern=TABLE)


class CheckIn(Strict):
    who: Optional[str] = Field(None, max_length=255)  # empty = yourself
    on_behalf_of: Optional[str] = Field(None, max_length=255)
    table_ref: Optional[str] = Field(None, max_length=512, pattern=TABLE)
    columns: Optional[List[str]] = Field(None, max_length=2000)  # empty = every column
    tool: Optional[str] = Field(None, max_length=255, pattern=r"^[^/\s]+/\S+$")
    engine: str = Field("", max_length=100)

    @model_validator(mode="after")
    def _something(self):
        if not self.table_ref and not self.tool:
            raise ValueError("name a table_ref or a tool")
        return self


class GuessIn(Strict):
    column: str = Field(min_length=1, max_length=255)
    tag: Literal["personal", "none", ""]
    kind: Optional[str] = Field(None, max_length=50)
    confidence: float = Field(ge=0, le=1)
    values: int = Field(ge=0)
    hits: int = Field(ge=0)


class SuggestionsIn(Strict):
    job_id: UUID
    attempt: int = Field(ge=1)
    rows: int = Field(ge=0)
    complete: bool
    guesses: List[GuessIn] = Field(max_length=10000)


def _since(days: int) -> datetime:
    return datetime.now(timezone.utc) - timedelta(days=days)


async def may_check_others(user: CurrentUser = Depends(get_current_user), db: Session = Depends(get_db)) -> bool:
    return user.is_superuser or await has_permission(db, user.user_id, "platform:write")


@router.get("/summary")
def summary(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, int]:
    def count(model, *conditions) -> int:
        return scoped(db.query(func.count()).select_from(model), model, user).filter(*conditions).scalar() or 0

    def total(condition):
        return func.coalesce(func.sum(case((condition, QueryDecision.count), else_=0)), 0)

    by_rule, denied = QueryDecision.policy_id.isnot(None), QueryDecision.decision == "deny"
    # Rows without a policy count tool calls. Rows with one count what each rule did.
    calls, blocked, watched = scoped(db.query(
        total(QueryDecision.policy_id.is_(None)),
        total(by_rule & denied & (QueryDecision.mode == "enforce")),
        total(by_rule & denied & (QueryDecision.mode == "watch")),
    ), QueryDecision, user).filter(QueryDecision.module == "access", QueryDecision.minute >= _since(7)).one()
    return {"agents": count(Agent, Agent.status == "active"),
            "policies": count(Policy, Policy.module == "access", Policy.mode != "off"),
            "tool_calls_7d": int(calls), "blocked_7d": int(blocked), "would_block_7d": int(watched),
            "open_findings": count(Finding, Finding.module == "access", Finding.status == "open")}


# ── Findings ────────────────────────────────────────────────────────────────
@router.get("/findings")
def list_findings(finding_status: Optional[Literal["open", "resolved"]] = Query(None, alias="status"),
                  limit: int = Query(200, ge=1, le=1000), db: Session = Depends(get_db),
                  user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    return access_findings.listed(db, user.bank_id, "access", finding_status, limit)


@router.post("/findings/refresh")
def refresh_findings(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """Run the permission-leak report now."""
    try:
        result = access_report.run(db, user.bank_id)
    except policyd.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))
    db.commit()
    return result


@router.post("/findings/{finding_id}/resolve")
def resolve_finding(finding_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    row = access_findings.resolve(db, user.bank_id, "access", finding_id, actor(user))
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return access_findings.shown(row)


# ── Scans ───────────────────────────────────────────────────────────────────
@router.post("/scans", response_model=JobOut, status_code=status.HTTP_202_ACCEPTED)
def scan_table(body: ScanIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """Look for personal data in a sample of the table and suggest column tags."""
    ref = body.table_ref.lower()
    known = destinations.lake_tables(db, user.bank_id)
    rule = scoped(db.query(TableRule), TableRule, user).filter(TableRule.table_ref == ref).first()
    place = destinations.place_of(rule, known, db) if rule else known.get(ref)
    dest = destinations.find_destination(db, place["destination_id"]) if place and place["destination_id"] else None
    if dest is None or dest.bank_id != user.bank_id:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This table is not in a lake we know")
    job = access_scans.enqueue(db, user.bank_id, ref, dest.destination_id, place["connection_id"])
    if job is None:
        job = scoped(db.query(PlatformJob), PlatformJob, user).filter(
            PlatformJob.dedupe_key == f"scan_personal:{dest.destination_id}:{ref}", PlatformJob.status.in_(("queued", "running"))).first()
        if job is None:
            raise HTTPException(status.HTTP_409_CONFLICT, detail="A scan of this table has just ended, try again")
        job.priority = min(job.priority, 100)  # a person waits for it now
    db.commit()
    return job


@router.get("/scans")
def list_scans(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """Every table we copy, when it was last scanned, and why not when it was not."""
    settings, now = access_scans.settings_of(db, user.bank_id), datetime.now(timezone.utc)
    tables = access_scans.tables_of(db, user.bank_id).values()
    return {"automatic": settings.scan_new, "again_after_days": settings.scan_again_days, "tables": [
        {"table_ref": t.ref, "destination": t.destination, "state": t.state, "reason": t.cannot or (t.job.error if t.state == "failed" else None),
         "scanned_at": t.last.scanned_at if t.last else None, "rows_read": t.last.rows_read if t.last else None,
         "complete": t.last.complete if t.last else None, "new_columns": t.new_columns[:100],
         "waiting_since": t.job.created_at if t.state in ("waiting", "running") else None,
         "due": settings.scan_new and access_scans.is_due(t, settings, now)} for t in tables]}


@internal.post("/suggestions")
def store_suggestions(body: SuggestionsIn, db: Session = Depends(get_db)) -> Dict[str, int]:
    try:
        return access_tags.store(db, body.job_id, body.attempt, body.guesses, body.rows, body.complete)
    except access_tags.StaleJob:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This scan belongs to another attempt")


# ── Decisions ───────────────────────────────────────────────────────────────
@router.get("/decisions", dependencies=[Depends(can_write)])
def list_decisions(days: int = Query(7, ge=1, le=90), limit: int = Query(500, ge=1, le=5000),
                   db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    """What each rule decided, per minute. ``target`` is known only for what was blocked."""
    since = _since(days)
    rows = (scoped(db.query(QueryDecision), QueryDecision, user)
            .filter(QueryDecision.module == "access", QueryDecision.minute >= since,
                    QueryDecision.policy_id.isnot(None))
            .order_by(QueryDecision.minute.desc()).limit(limit).all())
    names = dict(scoped(db.query(Policy.policy_id, Policy.name), Policy, user))
    targets = _targets(db, user, rows[-1].minute) if rows else {}
    return [{"minute": r.minute, "policy_id": r.policy_id, "policy_name": names.get(r.policy_id),
             "subject": r.subject, "decision": r.decision, "mode": r.mode, "count": r.count,
             "estimated_usd": r.estimated_usd,
             "target": ", ".join(targets.get((str(r.policy_id), r.subject, r.minute), [])[:5]) or None
             if r.decision == "deny" and r.mode == "enforce" else None} for r in rows]


def _targets(db: Session, user: CurrentUser, since: datetime) -> Dict[tuple, List[str]]:
    out: Dict[tuple, List[str]] = defaultdict(list)
    entries = (db.query(Evidence.subject, Evidence.body)
               .filter(Evidence.chain_id == evidence.chain_of(user.bank_id), Evidence.kind == "query_decision",
                       Evidence.at >= since).order_by(Evidence.seq.desc()).limit(20000))
    for subject, text in entries:
        body = json.loads(text)
        try:
            at = datetime.fromisoformat(str(body["at"])[:19]).replace(tzinfo=timezone.utc, second=0)
        except (KeyError, ValueError):
            continue
        found = out[str(body.get("policy")), subject, at]
        target = body.get("target")
        if target and target not in found:
            found.append(target)
    return out


@router.post("/check")
def check(body: CheckIn, db: Session = Depends(get_db), user: CurrentUser = Depends(enabled),
          others: bool = Depends(may_check_others)) -> Dict[str, Any]:
    """Ask the policy service what would happen. Nothing is recorded."""
    me = f"user:{user.user_id}"
    if (body.who not in (None, "", me) or body.on_behalf_of not in (None, "", me)) and not others:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="You may only check your own access")
    question = {
        "who": body.who or me, "on_behalf_of": body.on_behalf_of or "", "action": "tool" if body.tool else "query",
        "engine": body.engine or (f"mcp:{body.tool.split('/')[0]}" if body.tool else ""), "tool": body.tool or "",
        "tables": [{"ref": body.table_ref.lower(), "columns": body.columns or None}] if body.table_ref else [],
    }
    try:
        return policyd.ask(user.bank_id, [question], "access")[0]
    except policyd.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))
