"""Query cost firewall, third part: tokens of language models, and queries that need not run on Trino."""
from __future__ import annotations

from datetime import date, datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, worker_token
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.services.platform import cost_shortcuts, cost_tokens, evidence

router = APIRouter(dependencies=[Depends(module_enabled("cost"))])
internal_router = APIRouter(dependencies=[Depends(worker_token)])
Days = Query(30, ge=1, le=365)


# ── Language models ─────────────────────────────────────────────────────────
class TokenRow(BaseModel):
    day: date
    model: str = Field(max_length=255)
    caller: str = Field(max_length=255)
    person: str = Field("", max_length=255)
    calls: int = Field(ge=0)
    input_tokens: int = Field(ge=0)
    cached_tokens: int = Field(ge=0)
    output_tokens: int = Field(ge=0)
    usd: float = Field(ge=0)
    unpriced: int = Field(ge=0)


class TokensIn(BaseModel):
    bank_id: Optional[UUID] = None
    instance: str = Field(min_length=1, max_length=64)
    rows: List[TokenRow] = Field(max_length=100_000)


@internal_router.post("/tokens", status_code=status.HTTP_204_NO_CONTENT)
def store_tokens(body: TokensIn, db: Session = Depends(get_db)) -> Response:
    """Store the totals of one policyd copy: calls and tokens per day, model and caller."""
    cost_tokens.store(db, body.bank_id, body.instance, [r.model_dump() for r in body.rows])
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.get("/tokens")
def tokens(days: int = Days, db: Session = Depends(get_db),
           user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    """What language models used and cost, per model, caller and team."""
    since = (datetime.now(timezone.utc) - timedelta(days=days)).date()
    return cost_tokens.report(db, user.bank_id, since)


# ── Queries that need not run on Trino ──────────────────────────────────────
class ShortcutRow(BaseModel):
    fingerprint: str = Field(min_length=1, max_length=64)
    sql_shape: str = Field("", max_length=100_000)
    runs: int = Field(0, ge=0)
    could_move: int = Field(0, ge=0)
    moved: int = Field(0, ge=0)
    fell_back: int = Field(0, ge=0)
    same: int = Field(0, ge=0)
    different: int = Field(0, ge=0)
    unclear: int = Field(0, ge=0)
    reused: int = Field(0, ge=0)
    saved_usd: float = Field(0, ge=0)
    could_save_usd: float = Field(0, ge=0)
    reason: str = Field("", max_length=2000)
    difference: str = Field("", max_length=2000)
    result_columns: Optional[List[Dict[str, Any]]] = None
    trino_ms: int = Field(0, ge=0)
    duckdb_ms: int = Field(0, ge=0)


class ShortcutsIn(BaseModel):
    bank_id: Optional[UUID] = None
    rows: List[ShortcutRow] = Field(max_length=20_000)
    problem: Optional[str] = Field(None, max_length=2000)


@internal_router.post("/shortcuts")
def store_shortcuts(body: ShortcutsIn, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Add what one policyd copy counted, and return the queries that may move to DuckDB."""
    return cost_shortcuts.store(db, body.bank_id, [r.model_dump() for r in body.rows], body.problem)


@router.get("/shortcuts")
def shortcuts(days: int = Days, db: Session = Depends(get_db),
              user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    """What was answered without Trino, and which queries could be."""
    return cost_shortcuts.report(db, user.bank_id, days)


@router.post("/shortcuts/{fingerprint}/watch-again", status_code=status.HTTP_204_NO_CONTENT)
def watch_again(fingerprint: str, db: Session = Depends(get_db),
                user: CurrentUser = Depends(require_permission("platform:write"))) -> Response:
    """Forget the comparisons of one query, so that it is watched from the start."""
    if not cost_shortcuts.watch_again(db, user.bank_id, fingerprint):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This query is not known")
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="cost_shortcut_change", subject=fingerprint, body={"action": "watch again"})
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)
