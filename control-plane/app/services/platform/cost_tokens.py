"""What language models cost, per model, team and caller. The numbers come from the model gateway
through policyd, as the providers counted them, times the prices set in this product."""
from __future__ import annotations

from datetime import date
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.cost_more import CostToken
from app.models.cost_watch import CostTeam
from app.services.platform import cost_teams
from app.services.platform.cost_waste import NO_BANK_ID, owned

SUMS = ("calls", "input_tokens", "cached_tokens", "output_tokens", "usd", "unpriced")


def store(db: Session, bank_id: Optional[UUID], instance: str, rows: List[Dict[str, Any]]) -> None:
    t = CostToken
    if rows:
        put = insert(t).values([{**r, "bank_id": bank_id, "instance": instance} for r in rows])
        db.execute(put.on_conflict_do_update(
            index_elements=[func.coalesce(t.bank_id, NO_BANK_ID), t.day, t.model, t.caller, t.person, t.instance],
            set_={c: put.excluded[c] for c in SUMS}))
        db.commit()


def report(db: Session, bank_id: Optional[UUID], since: date, limit: int = 500) -> Dict[str, Any]:
    t = CostToken
    sums = [func.sum(getattr(t, c)).label(c) for c in SUMS]

    def add_up(*by, only=None) -> List[Dict[str, Any]]:
        q = owned(db.query(*by, *sums), t, bank_id).filter(t.day >= since)
        if only is not None:
            q = q.filter(only)
        q = q.group_by(*by).order_by(func.sum(t.usd).desc(), func.sum(t.input_tokens + t.output_tokens).desc()).limit(limit)
        return [{**{c.key: getattr(r, c.key) for c in by}, **{c: float(getattr(r, c)) if c == "usd" else int(getattr(r, c)) for c in SUMS}} for r in q]

    names = cost_teams.names_of_users(db, bank_id)
    callers = [{**r, "caller": names.get(r["caller"], r["caller"]), "person": names.get(r["person"], r["person"]) or None}
               for r in add_up(t.caller, t.person)]
    teams = []
    for team in owned(db.query(CostTeam), CostTeam, bank_id).order_by(CostTeam.name):
        mine = cost_teams.callers_like(db, bank_id, team.members, t.caller, t.person)
        if mine is not None:
            teams += [{"team": team.name, **r} for r in _total(add_up(t.model, only=mine))]
    return {"models": add_up(t.model), "callers": callers, "teams": teams}


def _total(rows: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    return [{c: sum(r[c] for r in rows) for c in SUMS}] if rows else []
