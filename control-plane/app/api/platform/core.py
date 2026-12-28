"""Routes every module shares: modules, policies, tags, table rules, agents, jobs, evidence."""
from __future__ import annotations

import json
from typing import List, Optional
from uuid import UUID

from fastapi import APIRouter, BackgroundTasks, Depends, HTTPException, Query, Response, status
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, scoped
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.models.auth import User
from app.models.connection import Connection
from app.models.platform import (
    MODULES, Agent, ColumnTag, Evidence, ModuleSetting, PlatformJob, Policy, TableRule,
)
from app.models.source_destination import Destination
from app.schemas.platform import (
    AgentIn, AgentOut, ColumnTagIn, ColumnTagOut, EvidenceCheck, EvidenceOut, JobOut, Module, ModuleIn,
    ModuleOut, PolicyIn, PolicyModule, PolicyOut, TableRuleIn, TableRuleOut,
)
from app.services.platform import capture_columns, cost_waste, evidence, privacy_anchor, privacy_carry

router = APIRouter()
can_write = require_permission("platform:write")


def _get(db: Session, model, key, value: UUID, user: CurrentUser):
    row = scoped(db.query(model), model, user).filter(key == value).first()
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return row


def _record(db: Session, user: CurrentUser, kind: str, subject: str, body: dict) -> None:
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind=kind, subject=subject, body=body)


def _save(db: Session, user: CurrentUser, what: str, kind: str, subject: str, body: dict) -> None:
    """Writes the change and its evidence. A second one of the same is a clear answer, not an error."""
    try:
        db.flush()  # before the evidence, which would meet the conflict first
    except IntegrityError:
        db.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"This {what} already exists")
    _record(db, user, kind, subject, body)
    db.commit()


# ── Modules ─────────────────────────────────────────────────────────────────
@router.get("/modules", response_model=List[ModuleOut])
def list_modules(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    found = {m.module: m for m in scoped(db.query(ModuleSetting), ModuleSetting, user)}
    return [ModuleOut(module=m, enabled=bool(found.get(m) and found[m].enabled),
                      options=found[m].options if m in found else {}) for m in MODULES]


@router.put("/modules/{module}", response_model=ModuleOut)
def set_module(module: Module, body: ModuleIn, background: BackgroundTasks, db: Session = Depends(get_db),
               user: CurrentUser = Depends(can_write)):
    row = scoped(db.query(ModuleSetting), ModuleSetting, user).filter(ModuleSetting.module == module).first()
    if row is None:
        row = ModuleSetting(module=module, options={}, bank_id=user.bank_id, created_by=user.user_id)
        db.add(row)
    row.enabled = body.enabled
    if body.options is not None:
        row.options = body.options
    _save(db, user, "module setting", "module_change", module, {"enabled": body.enabled})
    if module == "cost":  # the prices are here: work out the amounts of the queries already read
        background.add_task(cost_waste.reprice, user.bank_id)
    return ModuleOut(module=module, enabled=row.enabled, options=row.options)


# ── Policies ────────────────────────────────────────────────────────────────
@router.get("/policies", response_model=List[PolicyOut])
def list_policies(module: Optional[PolicyModule] = None, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(get_current_user)):
    query = scoped(db.query(Policy), Policy, user)
    if module:
        query = query.filter(Policy.module == module)
    return query.order_by(Policy.module, Policy.name).all()


@router.post("/policies", response_model=PolicyOut, status_code=status.HTTP_201_CREATED)
def create_policy(body: PolicyIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = Policy(**body.model_dump(), version=1, bank_id=user.bank_id, created_by=user.user_id)
    db.add(row)
    db.flush()
    _record(db, user, "policy_change", str(row.policy_id), {"action": "create", **body.model_dump()})
    db.commit()
    return row


@router.put("/policies/{policy_id}", response_model=PolicyOut)
def update_policy(policy_id: UUID, body: PolicyIn, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(can_write)):
    row = _get(db, Policy, Policy.policy_id, policy_id, user)
    if body.module != row.module:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="A policy cannot move to another module")
    for key, value in body.model_dump().items():
        setattr(row, key, value)
    row.version = Policy.version + 1
    db.flush()
    db.refresh(row)
    _record(db, user, "policy_change", str(policy_id),
            {"action": "update", "version": row.version, **body.model_dump()})
    db.commit()
    return row


@router.delete("/policies/{policy_id}", status_code=status.HTTP_204_NO_CONTENT)
def delete_policy(policy_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    row = _get(db, Policy, Policy.policy_id, policy_id, user)
    _record(db, user, "policy_change", str(policy_id), {"action": "delete", "version": row.version})
    db.delete(row)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


# ── Column tags ─────────────────────────────────────────────────────────────
@router.get("/tags", response_model=List[ColumnTagOut])
def list_tags(table_ref: Optional[str] = None, confirmed: Optional[bool] = None,
              db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    query = scoped(db.query(ColumnTag), ColumnTag, user)
    if table_ref:
        query = query.filter(ColumnTag.table_ref == table_ref.lower())
    if confirmed is not None:
        query = query.filter(ColumnTag.confirmed.is_(confirmed))
    return query.order_by(ColumnTag.table_ref, ColumnTag.column_name).all()


@router.put("/tags", response_model=ColumnTagOut)
def set_tag(body: ColumnTagIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    """A person's decision. It replaces every earlier tag on that column, suggestions included."""
    ref = body.table_ref.lower()
    scoped(db.query(ColumnTag), ColumnTag, user).filter(
        ColumnTag.table_ref == ref, ColumnTag.column_name == body.column_name,
    ).delete(synchronize_session=False)
    row = ColumnTag(table_ref=ref, column_name=body.column_name, tag=body.tag, kind=body.kind, set_by="person",
                    confirmed=True, bank_id=user.bank_id, created_by=user.user_id)
    db.add(row)
    _save(db, user, "tag", "tag_change", f"{ref}.{body.column_name}"[:512], {"tag": body.tag, "kind": body.kind})
    return row


# ── Table rules ─────────────────────────────────────────────────────────────
@router.get("/table-rules", response_model=List[TableRuleOut])
def list_table_rules(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    return scoped(db.query(TableRule), TableRule, user).order_by(TableRule.table_ref).all()


@router.put("/table-rules", response_model=TableRuleOut)
def set_table_rule(body: TableRuleIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    values = body.model_dump()
    values["table_ref"] = body.table_ref.lower()
    capture_columns.refuse_person_key(db, values["table_ref"], body.person_key, user.bank_id)
    try:
        privacy_carry.refuse_person_key(db, values["table_ref"], body.person_key, user.bank_id)
    except privacy_carry.Refused as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc))
    row = scoped(db.query(TableRule), TableRule, user).filter(TableRule.table_ref == values["table_ref"]).first()
    for model, key in ((Connection, "connection_id"), (Destination, "destination_id")):
        if values[key] is not None and values[key] != getattr(row, key, None) and not user.is_superuser and scoped(
                db.query(model), model, user).filter(getattr(model, key) == values[key]).first() is None:
            raise HTTPException(status.HTTP_404_NOT_FOUND, detail=f"There is no such {key.removesuffix('_id')}")
    if row is None:
        row = TableRule(bank_id=user.bank_id, created_by=user.user_id)
        db.add(row)
    for key, value in values.items():
        setattr(row, key, value)
    _save(db, user, "table rule", "table_rule_change", values["table_ref"], body.model_dump(mode="json"))
    return row


# ── Agents ──────────────────────────────────────────────────────────────────
@router.get("/agents", response_model=List[AgentOut])
def list_agents(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    return scoped(db.query(Agent), Agent, user).order_by(Agent.name).all()


@router.post("/agents", response_model=AgentOut, status_code=status.HTTP_201_CREATED)
def create_agent(body: AgentIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)):
    owner = body.owner_user_id or user.user_id
    if scoped(db.query(User.user_id), User, user).filter(User.user_id == owner).first() is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The owner is not a user here")
    row = Agent(name=body.name, external_subject=body.external_subject, purpose=body.purpose,
                owner_user_id=owner, bank_id=user.bank_id, created_by=user.user_id)
    db.add(row)
    _save(db, user, "agent", "agent_change", body.external_subject, {"action": "create", "owner": str(owner)})
    return row


@router.post("/agents/{agent_id}/{action}", response_model=AgentOut)
def set_agent_status(agent_id: UUID, action: str, db: Session = Depends(get_db),
                     user: CurrentUser = Depends(can_write)):
    states = {"enable": "active", "disable": "disabled"}
    if action not in states:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    row = _get(db, Agent, Agent.agent_id, agent_id, user)
    row.status = states[action]
    _record(db, user, "agent_change", row.external_subject, {"action": action})
    db.commit()
    return row


# ── Jobs and evidence ───────────────────────────────────────────────────────
@router.get("/jobs", response_model=List[JobOut])
def list_jobs(module: Optional[Module] = None, table_ref: Optional[str] = None,
              job_status: Optional[str] = Query(None, alias="status"), limit: int = Query(50, ge=1, le=500),
              db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    query = scoped(db.query(PlatformJob), PlatformJob, user)
    if module:
        query = query.filter(PlatformJob.module == module)
    if table_ref:
        query = query.filter(PlatformJob.table_ref == table_ref.lower())
    if job_status:
        query = query.filter(PlatformJob.status == job_status)
    return query.order_by(PlatformJob.created_at.desc()).limit(limit).all()


@router.get("/evidence", response_model=List[EvidenceOut], dependencies=[Depends(can_write)])
def list_evidence(kind: Optional[str] = None, subject: Optional[str] = None, before_seq: Optional[int] = None,
                  limit: int = Query(100, ge=1, le=1000), db: Session = Depends(get_db),
                  user: CurrentUser = Depends(get_current_user)):
    query = db.query(Evidence).filter(Evidence.chain_id == evidence.chain_of(user.bank_id))
    if kind:
        query = query.filter(Evidence.kind == kind)
    if subject:
        query = query.filter(Evidence.subject == subject)
    if before_seq:
        query = query.filter(Evidence.seq < before_seq)
    return [EvidenceOut(seq=r.seq, at=r.at, actor=r.actor, kind=r.kind, subject=r.subject,
                        body=json.loads(r.body), prev_hash=r.prev_hash, hash=r.hash)
            for r in query.order_by(Evidence.seq.desc()).limit(limit)]


@router.get("/evidence/verify", response_model=EvidenceCheck)
def verify_evidence(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    copy = privacy_anchor.of(db, user.bank_id)
    return {**evidence.verify(db, user.bank_id), "separate_owner": evidence.separate_owner(db),
            "outside_copy": bool(copy and copy.enabled and copy.written_seq and not copy.error)}
