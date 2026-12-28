"""What teams spend, and the alerts about it. A team budget only warns. To refuse queries, a
cost rule needs a budget of its own.

Tokens of language models count too. Two sources count the same queries in part: the imported history (real use, some hours late) and
the SQL gateway (estimates, at once). Per engine and day the larger of the two is taken, so that
nothing is counted twice.
"""
from __future__ import annotations

import logging
from datetime import date, datetime, time, timedelta, timezone
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy import cast, func, or_
from sqlalchemy.orm import Session
from sqlalchemy.types import Date

from app.database import SessionLocal
from app.models.cost_more import CostToken
from app.models.cost_watch import CostTeam
from app.models.platform import CostSpend, ModuleSetting, Policy, WarehouseQuery
from app.models.auth import User
from app.services.platform.cost_alerts import close_alert, raise_alert
from app.services.platform.cost_waste import owned

logger = logging.getLogger(__name__)
USUAL_DAYS = 14
ENOUGH_DAYS = 5  # days with spend, before a jump can be told from normal use
SMALLEST_JUMP = 1.0  # USD
SHARED_WARN = 0.8

_COLUMNS = {"role": WarehouseQuery.role_name, "tag": WarehouseQuery.query_tag, "warehouse": WarehouseQuery.place}


def split(member: str) -> Tuple[str, str]:
    """``role:analyst`` → role, analyst. Anything else is the name of a caller, such as ``anna``
    or ``agent:weekly-report``."""
    kind, _, rest = member.strip().partition(":")
    return (kind.lower(), rest.strip()) if kind.lower() in _COLUMNS else ("caller", member.strip())


def _like(column, pattern: str):
    text = pattern.lower().replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_").replace("*", "%")
    return func.lower(column).like(text, escape="\\")


def names_of_users(db: Session, bank_id: Optional[UUID]) -> Dict[str, str]:
    """The gateways know a person by ``user:<id>``."""
    return {f"user:{i}": name for i, name in owned(db.query(User.user_id, User.username), User, bank_id)}


def callers_like(db: Session, bank_id: Optional[UUID], members: List[str], *columns):
    """A condition: one of these columns holds a caller that belongs to the members. None without such members."""
    names = [name for kind, name in map(split, members) if kind == "caller"]
    if not names:
        return None
    people = [f"user:{i}" for (i,) in owned(db.query(User.user_id), User, bank_id).filter(
        or_(*[_like(c, n) for n in names for c in (User.username, User.email)]))]
    return or_(*[_like(c, n) for n in names for c in columns], *[c.in_(people) for c in columns if people])


def spend(db: Session, bank_id: Optional[UUID], members: List[str], since: date) -> Dict[date, float]:
    q, s = WarehouseQuery, CostSpend
    parts = [split(m) for m in members]
    found: Dict[Tuple[date, str], float] = {}
    wanted = [_like(_COLUMNS.get(kind, q.subject), name) for kind, name in parts]
    if not wanted:
        return {}
    day = cast(func.timezone("UTC", q.started_at), Date)
    for d, engine, usd in (owned(db.query(day, q.engine, func.sum(q.cost_usd)), q, bank_id)
                           .filter(q.started_at >= datetime.combine(since, time.min, timezone.utc),
                                   q.cost_usd.isnot(None), or_(*wanted)).group_by(day, q.engine)):
        found[d, engine] = float(usd)
    callers = callers_like(db, bank_id, members, s.subject)
    if callers is not None:
        for d, engine, usd in (owned(db.query(s.day, s.engine, func.sum(s.usd)), s, bank_id)
                               .filter(s.day >= since, s.subject.notlike("rule:%"), s.engine.notlike("model:%"),
                                       callers).group_by(s.day, s.engine)):
            found[d, engine] = max(found.get((d, engine), 0.0), float(usd))
        # Language models from their own table, where a call of an agent for a person counts once.
        t = CostToken
        for d, usd in (owned(db.query(t.day, func.sum(t.usd)), t, bank_id)
                       .filter(t.day >= since, callers_like(db, bank_id, members, t.caller, t.person)).group_by(t.day)):
            found[d, "models"] = float(usd)
    out: Dict[date, float] = {}
    for (d, _), usd in found.items():
        out[d] = out.get(d, 0.0) + usd
    return out


def standing(db: Session, team: CostTeam, today: Optional[date] = None) -> Dict[str, Any]:
    today = today or datetime.now(timezone.utc).date()
    days = spend(db, team.bank_id, team.members, min(today.replace(day=1), today - timedelta(days=USUAL_DAYS)))
    before = [usd for d, usd in days.items() if today - timedelta(days=USUAL_DAYS) <= d < today and usd > 0]
    return {"today_usd": days.get(today, 0.0),
            "month_usd": sum(usd for d, usd in days.items() if d >= today.replace(day=1)),
            "usual_day_usd": sum(before) / len(before) if len(before) >= ENOUGH_DAYS else None}


def _budget_alert(db: Session, team: CostTeam, period: str, when: str, used: float, budget: Optional[float]) -> None:
    if not budget or used < budget * team.warn_percent / 100:
        return
    key, over = f"team:{team.cost_team_id}:{period}:{when}", used >= budget
    if over:
        close_alert(db, team.bank_id, f"{key}:warn", "The budget is used up now")
    raise_alert(db, team.bank_id, f"{key}:{'over' if over else 'warn'}", once=True, kind="cost_team_budget",
                severity="error" if over else "warning",
                title=f"Team {team.name} used {used / budget:.0%} of its {period} budget",
                message=f"${used:.2f} of ${budget:.2f} ({when}, UTC). Queries are not refused by this budget.",
                context={"team_id": str(team.cost_team_id)})


def check_team(db: Session, team: CostTeam, today: date) -> None:
    now = standing(db, team, today)
    _budget_alert(db, team, "daily", today.isoformat(), now["today_usd"], team.daily_usd)
    _budget_alert(db, team, "monthly", today.strftime("%Y-%m"), now["month_usd"], team.monthly_usd)
    usual = now["usual_day_usd"]
    if team.jump_factor and usual and now["today_usd"] >= max(usual * team.jump_factor, SMALLEST_JUMP):
        raise_alert(db, team.bank_id, f"team:{team.cost_team_id}:jump:{today}", once=True, kind="cost_team_jump",
                    severity="warning", title=f"Team {team.name} spends much more than usual",
                    message=f"${now['today_usd']:.2f} on {today} so far. A usual day costs ${usual:.2f} (average of the "
                            f"days with queries in the last {USUAL_DAYS}).",
                    context={"team_id": str(team.cost_team_id)})


def check_shared_rule(db: Session, rule: Policy, today: date) -> None:
    """A budget that several callers share stops all of them at once, so say it before."""
    s, account = CostSpend, f"rule:{rule.policy_id}"
    for period, name, first, when in (("daily", "daily_usd_budget", today, today.isoformat()),
                                      ("monthly", "monthly_usd_budget", today.replace(day=1), today.strftime("%Y-%m"))):
        budget = rule.rule.get(name)
        if not budget:
            continue
        used = float(owned(db.query(func.sum(s.usd)), s, rule.bank_id).filter(s.subject == account, s.day >= first).scalar() or 0)
        if used < budget * SHARED_WARN:
            continue
        over = used >= budget
        effect = "Its next queries are refused." if rule.mode == "enforce" else "The rule only watches, so nothing is refused."
        raise_alert(db, rule.bank_id, f"{account}:{period}:{when}:{'over' if over else 'warn'}", once=True, kind="cost_rule_budget",
                    severity="error" if over and rule.mode == "enforce" else "warning",
                    title=f"The shared {period} budget of rule {rule.name} is {used / budget:.0%} used",
                    message=f"${used:.2f} of ${budget:.2f} ({when}, UTC), by estimate. {effect if over else 'At 100% the rule applies.'}",
                    context={"policy_id": str(rule.policy_id)})


def check_all() -> None:
    today = datetime.now(timezone.utc).date()
    with SessionLocal() as db:
        def on(model):
            return (db.query(model).join(ModuleSetting, ModuleSetting.bank_id.is_not_distinct_from(model.bank_id))
                    .filter(ModuleSetting.module == "cost", ModuleSetting.enabled.is_(True)))

        work = [(check_team, CostTeam, t.cost_team_id) for t in on(CostTeam)]
        work += [(check_shared_rule, Policy, p.policy_id) for p in on(Policy).filter(Policy.module == "cost", Policy.mode != "off")
                 if p.rule.get("budget_shared")]
        for check, model, key in work:
            try:
                check(db, db.get(model, key), today)
                db.commit()
            except Exception as exc:  # noqa: BLE001 - one team must not hide the others
                db.rollback()
                logger.error("Cost budgets: %s %s failed (%s)", model.__tablename__, key, type(exc).__name__)
