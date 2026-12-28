"""Query cost firewall, second part: logins that are watched, idle time, teams, reasons, exports."""
from __future__ import annotations

import json
from dataclasses import asdict
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, Response, status
from fastapi.responses import StreamingResponse
from pydantic import BaseModel, Field, field_validator, model_validator
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled, scoped
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import SessionLocal, get_db
from app.models.connector import ConnectorDefinition
from app.models.cost_watch import CostLogin, CostPlace, CostStop, CostTeam
from app.models.platform import Evidence, Policy
from app.models.source_destination import Destination
from app.services.platform import (
    connect_settings, cost_controls, cost_engines, cost_focus, cost_guard, cost_idle, cost_imports, cost_sources, cost_stages, cost_teams, evidence,
)
from app.services.platform.cost_alerts import close_alert
from app.services.platform.cost_client import SourceError
from app.services.platform.cost_limits import Limits, without_effect

router = APIRouter(dependencies=[Depends(module_enabled("cost"))])
can_write = require_permission("platform:write")
Days = Query(30, ge=1, le=365)


# ── Logins: import on a schedule, watch running queries ─────────────────────
class LoginIn(BaseModel):
    import_every_minutes: Optional[int] = Field(None, ge=15, le=10_080)
    guard_mode: Literal["off", "watch", "enforce"] = "off"
    guard_every_seconds: int = Field(30, ge=5, le=600)
    guard_limits: Limits = Limits()

    @model_validator(mode="after")
    def _a_limit(self):
        if self.guard_mode != "off" and not self.guard_limits.any():
            raise ValueError("Set at least one limit before you switch the guard on")
        return self


def _logins(db: Session, user: CurrentUser):
    """Without the warehouses that data is written to: those belong to the connect service."""
    return (scoped(db.query(Destination, ConnectorDefinition.connector_type), Destination, user)
            .join(ConnectorDefinition, ConnectorDefinition.connector_id == Destination.connector_definition_id)
            .filter(Destination.is_deleted.is_(False), ConnectorDefinition.connector_type.in_(cost_sources.ENGINES),
                    ~Destination.connection_config.has_key(connect_settings.KEY)))


def _login(db: Session, user: CurrentUser, destination_id: UUID):
    found = _logins(db, user).filter(Destination.destination_id == destination_id).first()
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Login not found")
    return found


def _shown(db: Session, target: Destination, engine: str, row: Optional[CostLogin]) -> Dict[str, Any]:
    row = row or CostLogin(destination_id=target.destination_id, bank_id=target.bank_id, engine=engine, guard_mode="off",
                           guard_every_seconds=30, guard_limits={})
    limits = Limits(**row.guard_limits)
    places = [p.place for p in db.query(CostPlace).filter(CostPlace.destination_id == target.destination_id)]
    return {
        "destination_id": target.destination_id, "name": target.destination_name, "engine": engine,
        "import_every_minutes": row.import_every_minutes, "imported_at": row.imported_at,
        "import_failed_at": row.import_failed_at, "guard_mode": row.guard_mode,
        "guard_every_seconds": row.guard_every_seconds, "guard_limits": limits.model_dump(),
        "looked_at": row.looked_at, "look_error": row.look_error,
        "notes": without_effect(engine, limits, cost_guard.known_for(db, row, limits), places),
    }


@router.get("/logins")
def logins(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    rows = {r.destination_id: r for r in scoped(db.query(CostLogin), CostLogin, user)}
    return [_shown(db, target, engine, rows.get(target.destination_id))
            for target, engine in _logins(db, user).order_by(Destination.destination_name)]


@router.put("/logins/{destination_id}")
def set_login(destination_id: UUID, body: LoginIn, db: Session = Depends(get_db),
              user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    target, engine = _login(db, user, destination_id)
    row = db.get(CostLogin, destination_id)
    if row is None:
        row = CostLogin(destination_id=destination_id, bank_id=target.bank_id, engine=engine)
        db.add(row)
    if row.import_every_minutes != body.import_every_minutes:
        row.import_due_at = None  # the next one starts at once
    if body.import_every_minutes is None:
        row.import_failed_at = None
        close_alert(db, target.bank_id, cost_imports.alert_key(destination_id), "Scheduled imports were switched off")
    row.engine, row.look_at, row.look_error, row.look_failed_since = engine, None, None, None
    row.import_every_minutes, row.guard_every_seconds = body.import_every_minutes, body.guard_every_seconds
    row.guard_mode, row.guard_limits = body.guard_mode, body.guard_limits.model_dump(exclude_defaults=True)
    if body.guard_mode == "off":
        cost_guard.switched_off(db, row)
    kept = body.model_dump()
    kept["guard_limits"]["exempt_users"] = len(body.guard_limits.exempt_users)  # evidence holds no names
    evidence.append(db, bank_id=target.bank_id, actor=actor(user), kind="cost_login_change", subject=str(destination_id), body=kept)
    db.commit()
    return _shown(db, target, engine, row)


@router.get("/logins/{destination_id}/controls")
def controls(destination_id: UUID, db: Session = Depends(get_db),
             user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    """The warehouse's own limits, as commands for its administrator. Nothing is run."""
    target, engine = _login(db, user, destination_id)
    row = db.get(CostLogin, destination_id)
    config = dict(target.connection_config or {})
    names = [p.name for p in db.query(CostPlace).filter(CostPlace.destination_id == destination_id).order_by(CostPlace.name)]
    if not names and config.get("warehouse"):
        names = [str(config["warehouse"])]
    return {"engine": engine, "documentation": cost_controls.DOCS[engine], "stages": cost_stages.of(engine), "gateway": cost_stages.GATEWAY,
            "controls": cost_controls.controls(engine, config, Limits(**(row.guard_limits if row else {})), names)}


@router.get("/logins/{destination_id}/own-limits")
def own_limits(destination_id: UUID, db: Session = Depends(get_db),
               user: CurrentUser = Depends(can_write)) -> List[Dict[str, Any]]:
    """Asks the warehouse now which of its own limits are in force. Changes nothing there."""
    target, engine = _login(db, user, destination_id)
    config = dict(target.connection_config or {})
    db.commit()  # no open transaction while the warehouse answers
    try:
        with cost_sources.connect(engine, config) as client:
            return [asdict(found) for found in client.own_limits()]
    except SourceError as exc:
        raise HTTPException(status.HTTP_502_BAD_GATEWAY, detail=str(exc))


@router.get("/stops")
def stops(days: int = Days, db: Session = Depends(get_db),
          user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    s = CostStop
    names = dict(scoped(db.query(Destination.destination_id, Destination.destination_name), Destination, user).all())
    rows = (scoped(db.query(s), s, user).filter(s.found_at >= datetime.now(timezone.utc) - timedelta(days=days))
            .order_by(s.found_at.desc()).limit(500))
    return [{**{c: getattr(r, c) for c in (
        "cost_stop_id", "engine", "external_id", "subject", "place", "sql_shape", "mode", "state", "reason", "error",
        "started_at", "found_at", "asked_at", "ended_at", "running_ms", "bytes_scanned", "estimated_usd")},
        "login": names.get(r.destination_id)} for r in rows]


# ── Suggestions ─────────────────────────────────────────────────────────────
@router.get("/idle")
def idle(days: int = Days, db: Session = Depends(get_db),
         user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return cost_idle.report(db, user.bank_id, days)


@router.get("/engines")
def engines(days: int = Days, db: Session = Depends(get_db),
            user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return cost_engines.suggestions(db, user.bank_id, days)


# ── Why queries were refused ────────────────────────────────────────────────
@router.get("/refusals", dependencies=[Depends(can_write)])
def refusals(days: int = Days, db: Session = Depends(get_db),
             user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    """The newest refused queries with the reason that was given."""
    names = {str(i): n for i, n in scoped(db.query(Policy.policy_id, Policy.name), Policy, user).filter(Policy.module == "cost")}
    entries = (db.query(Evidence.at, Evidence.subject, Evidence.body)
               .filter(Evidence.chain_id == evidence.chain_of(user.bank_id), Evidence.kind == "query_decision",
                       Evidence.at >= datetime.now(timezone.utc) - timedelta(days=days))
               .order_by(Evidence.seq.desc()).limit(20_000))
    out: List[Dict[str, Any]] = []
    for at, subject, text in entries:
        body = json.loads(text)
        if body.get("policy") in names:
            out.append({"at": body.get("at") or at, "subject": subject, "policy_id": body["policy"],
                        "policy_name": names[body["policy"]], "reason": body.get("reason")})
            if len(out) >= 200:
                break
    return out


# ── Teams ───────────────────────────────────────────────────────────────────
class TeamIn(BaseModel):
    name: str = Field(min_length=1, max_length=255)
    members: List[str] = Field(min_length=1, max_length=200)
    daily_usd: Optional[float] = Field(None, gt=0)
    monthly_usd: Optional[float] = Field(None, gt=0)
    warn_percent: int = Field(80, ge=1, le=100)
    jump_factor: Optional[float] = Field(None, ge=1.1, le=100)

    @field_validator("members")
    @classmethod
    def _named(cls, members: List[str]) -> List[str]:
        members = list(dict.fromkeys(m.strip() for m in members if m.strip()))
        if not members or any(not cost_teams.split(m)[1] or len(m) > 255 for m in members):
            raise ValueError("Each member needs a name, such as anna, role:analyst, tag:marketing* or warehouse:BI")
        return members


def _team(db: Session, user: CurrentUser, team_id: UUID) -> CostTeam:
    row = scoped(db.query(CostTeam), CostTeam, user).filter(CostTeam.cost_team_id == team_id).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Team not found")
    return row


def _team_shown(db: Session, row: CostTeam) -> Dict[str, Any]:
    return {**{c: getattr(row, c) for c in ("cost_team_id", *TeamIn.model_fields)}, **cost_teams.standing(db, row)}


def _keep_team(db: Session, user: CurrentUser, row: CostTeam, body: TeamIn, action: str) -> Dict[str, Any]:
    taken = (scoped(db.query(CostTeam.cost_team_id), CostTeam, user)
             .filter(func.lower(CostTeam.name) == body.name.strip().lower(), CostTeam.cost_team_id != row.cost_team_id).first()
             if row.cost_team_id else
             scoped(db.query(CostTeam.cost_team_id), CostTeam, user).filter(func.lower(CostTeam.name) == body.name.strip().lower()).first())
    if taken:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Another team has this name")
    for key, value in body.model_dump().items():
        setattr(row, key, value)
    row.name = body.name.strip()
    db.add(row)
    db.flush()
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="cost_team_change", subject=str(row.cost_team_id),
                    body={"action": action, **body.model_dump(exclude={"members", "name"}), "members": len(body.members)})
    db.commit()
    return _team_shown(db, row)


@router.get("/teams")
def teams(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return [_team_shown(db, t) for t in scoped(db.query(CostTeam), CostTeam, user).order_by(CostTeam.name).all()]


@router.post("/teams", status_code=status.HTTP_201_CREATED)
def add_team(body: TeamIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    return _keep_team(db, user, CostTeam(bank_id=user.bank_id), body, "create")


@router.put("/teams/{team_id}")
def set_team(team_id: UUID, body: TeamIn, db: Session = Depends(get_db),
             user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    return _keep_team(db, user, _team(db, user, team_id), body, "update")


@router.delete("/teams/{team_id}", status_code=status.HTTP_204_NO_CONTENT)
def delete_team(team_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    db.delete(_team(db, user, team_id))
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="cost_team_change", subject=str(team_id),
                    body={"action": "delete"})
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


# ── FOCUS export ────────────────────────────────────────────────────────────
Month = Query(pattern=r"^20\d\d-(0[1-9]|1[0-2])$")


@router.get("/focus")
def focus(month: str = Month, user: CurrentUser = Depends(get_current_user)) -> StreamingResponse:
    """One month as CSV in the FOCUS format. ``/focus/metadata`` belongs to it."""
    first, bank_id = cost_focus.month_of(month), user.bank_id

    def text():
        with SessionLocal() as db:  # the session of the request is closed before the body is sent
            yield from cost_focus.as_csv(db, bank_id, first)

    return StreamingResponse(text(), media_type="text/csv; charset=utf-8", headers={
        "Content-Disposition": f'attachment; filename="focus-{cost_focus.VERSION}-{month}.csv"'})


@router.get("/focus/metadata")
def focus_metadata(month: str = Month, db: Session = Depends(get_db),
                   user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    return cost_focus.metadata(db, user.bank_id, cost_focus.month_of(month))
