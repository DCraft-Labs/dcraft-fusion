"""Request and response shapes shared by the platform modules.

The policy rule shapes here are the contract between the console, the control plane and
the Go policy service (``platform-go/internal/contract``). Change them in both places.
"""
from __future__ import annotations

import re
from datetime import datetime
from typing import Any, Dict, List, Literal, Optional, Union
from uuid import UUID

from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator

Module = Literal["upkeep", "privacy", "cost", "access", "residency"]
PolicyModule = Literal["cost", "access", "residency"]
Mode = Literal["off", "watch", "enforce"]
Tag = Literal["personal", "sensitive", "financial", "none"]
MaskType = Literal["NULL", "REDACT", "SHOW_LAST_4", "SHOW_FIRST_4", "DATE_SHOW_YEAR", "HASH"]


class Strict(BaseModel):
    model_config = ConfigDict(extra="forbid")


class Out(BaseModel):
    model_config = ConfigDict(from_attributes=True)


# ── Policies ────────────────────────────────────────────────────────────────
class Scope(Strict):
    """Who and what a policy covers. ``*`` matches everything; ``lake.*`` matches a schema."""

    subjects: List[str] = Field(default_factory=lambda: ["*"])  # user:<id> | role:<name> | agent:<subject> | *
    tables: List[str] = Field(default_factory=lambda: ["*"])
    tools: List[str] = Field(default_factory=list)  # MCP tools, "<server>/<tool>"
    engines: List[str] = Field(default_factory=list)  # empty = every engine


class CostRule(Strict):
    max_bytes_per_query: Optional[int] = Field(None, gt=0)
    max_usd_per_query: Optional[float] = Field(None, gt=0)
    daily_usd_budget: Optional[float] = Field(None, gt=0)
    require_filter_over_bytes: Optional[int] = Field(None, gt=0)
    block_select_star_over_bytes: Optional[int] = Field(None, gt=0)
    monthly_usd_budget: Optional[float] = Field(None, gt=0)
    budget_shared: Optional[bool] = None  # one budget for everyone the rule covers, instead of one each
    max_repeats: Optional[int] = Field(None, ge=1, le=100_000)  # runs of nearly the same query by one caller
    repeat_minutes: Optional[int] = Field(None, ge=1, le=60)
    block_unsure: Optional[bool] = None  # judge a query by the most it could read

    @model_validator(mode="after")
    def _one_limit(self):
        options = ("budget_shared", "repeat_minutes", "block_unsure")
        if not any(v is not None for k, v in self.__dict__.items() if k not in options):
            raise ValueError("a cost rule needs at least one limit")
        if self.budget_shared and self.daily_usd_budget is None and self.monthly_usd_budget is None:
            raise ValueError("a shared budget needs a daily or monthly budget")
        if (self.max_repeats is None) != (self.repeat_minutes is None):
            raise ValueError("a limit on repeats needs both a number of runs and a number of minutes")
        return self


class AccessRule(Strict):
    effect: Literal["allow", "mask", "filter", "deny"]
    tags: List[Tag] = Field(default_factory=list)  # empty = the whole table
    columns: List[str] = Field(default_factory=list)
    mask_type: MaskType = "REDACT"
    row_filter: Optional[str] = None

    @model_validator(mode="after")
    def _complete(self):
        if self.effect == "filter" and not self.row_filter:
            raise ValueError("effect 'filter' needs row_filter")
        if self.effect == "mask" and not (self.tags or self.columns):
            raise ValueError("effect 'mask' needs tags or columns")
        return self


class ResidencyRule(Strict):
    tags: List[Tag] = Field(default_factory=lambda: ["personal"])
    allowed_regions: List[str] = Field(min_length=1)
    effect: Literal["mask", "deny"] = "deny"
    pause_running: bool = False  # enforced: also stop connections that already run

    @field_validator("allowed_regions")
    @classmethod
    def _readable(cls, value: List[str]) -> List[str]:
        out = [v.strip().lower() for v in value]
        for v in out:
            name = v[4:] if v.startswith("not:") else v
            if not re.fullmatch(r"country:[a-z]{2}|area:(eu|eea|adequate)|(?!country:|area:|not:)\S+", name) or name == "country:eu":
                raise ValueError(f"'{v}' is not a region, 'country:' with two letters, or 'area:' with eu, eea or adequate")
        return out


RULE_TYPES = {"cost": CostRule, "access": AccessRule, "residency": ResidencyRule}


class PolicyIn(Strict):
    module: PolicyModule
    name: str = Field(min_length=1, max_length=255)
    scope: Scope = Field(default_factory=Scope)
    rule: Dict[str, Any]
    mode: Mode = "watch"

    @model_validator(mode="after")
    def _rule_matches_module(self):
        self.rule = RULE_TYPES[self.module](**self.rule).model_dump(exclude_none=True)
        return self


class PolicyOut(Out):
    policy_id: UUID
    module: str
    name: str
    scope: Dict[str, Any]
    rule: Dict[str, Any]
    mode: str
    version: int
    updated_at: datetime


# ── Tags, table rules, agents, modules ──────────────────────────────────────
class ColumnTagIn(Strict):
    table_ref: str = Field(min_length=3, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")
    column_name: str = Field(min_length=1, max_length=255)
    tag: Tag
    kind: Optional[str] = Field(None, max_length=50)


class ColumnTagOut(Out):
    column_tag_id: UUID
    table_ref: str
    column_name: str
    tag: str
    kind: Optional[str]
    set_by: str
    confidence: Optional[float]
    confirmed: bool


class UpkeepSettings(Strict):
    enabled: bool = True
    target_file_mb: int = Field(256, ge=16, le=2048)
    keep_snapshots: int = Field(20, ge=1)
    keep_days: int = Field(5, ge=1)
    interval_minutes: int = Field(60, ge=5)
    # Versions of a table, however young: all are in its metadata file, which every commit writes again. 0 = no limit.
    max_snapshots: int = Field(2000, ge=0)
    sort_by: List[str] = Field(default_factory=list, max_length=4)


class TableRuleIn(Strict):
    table_ref: str = Field(min_length=3, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")
    connection_id: Optional[UUID] = None
    destination_id: Optional[UUID] = None
    person_key: Optional[str] = Field(None, max_length=255)
    region: Optional[str] = Field(None, max_length=30)
    retention_days: Optional[int] = Field(None, ge=1)
    upkeep: UpkeepSettings = Field(default_factory=UpkeepSettings)


class TableRuleOut(Out):
    table_rule_id: UUID
    table_ref: str
    connection_id: Optional[UUID]
    destination_id: Optional[UUID]
    person_key: Optional[str]
    region: Optional[str]
    retention_days: Optional[int]
    upkeep: Dict[str, Any]


class AgentIn(Strict):
    name: str = Field(min_length=1, max_length=255)
    external_subject: str = Field(min_length=1, max_length=255)
    owner_user_id: Optional[UUID] = None  # defaults to the caller
    purpose: Optional[str] = None


class AgentOut(Out):
    agent_id: UUID
    name: str
    external_subject: str
    owner_user_id: UUID
    purpose: Optional[str]
    status: str


class ModuleOut(BaseModel):
    module: Module
    enabled: bool
    options: Dict[str, Any]


class ModuleIn(Strict):
    enabled: bool
    options: Optional[Dict[str, Any]] = Field(None, description="All options of the module. Left out: they stay as they are")


# ── Evidence ────────────────────────────────────────────────────────────────
class EvidenceOut(BaseModel):
    seq: int
    at: datetime
    actor: str
    kind: str
    subject: str
    body: Dict[str, Any]
    prev_hash: str
    hash: str


class EvidenceCheck(BaseModel):
    ok: bool
    entries: int
    first_bad_seq: Optional[int] = None
    separate_owner: bool  # the database keeps the application's login from changing the ledger
    outside_copy: bool  # its hash is copied to a bucket, and the last copy worked


# ── Jobs ────────────────────────────────────────────────────────────────────
class JobOut(Out):
    job_id: UUID
    module: str
    kind: str
    table_ref: Optional[str]
    connection_id: Optional[UUID]
    destination_id: Optional[UUID]
    status: str
    attempts: int
    max_attempts: int
    created_at: datetime
    finished_at: Optional[datetime]
    result: Dict[str, Any]
    error: Optional[str]


# ── Internal API used by the Go services ────────────────────────────────────
class JobClaimIn(Strict):
    worker: str = Field(min_length=1, max_length=255)
    kinds: List[str] = Field(min_length=1)
    lease_seconds: int = Field(120, ge=10, le=3600)


class JobClaimed(BaseModel):
    job_id: UUID
    module: str
    kind: str
    bank_id: Optional[UUID]
    connection_id: Optional[UUID]
    destination_id: Optional[UUID]
    table_ref: Optional[str]
    payload: Dict[str, Any]
    attempt: int
    lease_until: datetime


class JobRenewIn(Strict):
    worker: str
    attempt: int
    lease_seconds: int = Field(120, ge=10, le=3600)


class JobFinishIn(Strict):
    worker: str
    attempt: int
    ok: bool
    result: Dict[str, Any] = Field(default_factory=dict)
    error: Optional[str] = None
    retry: bool = True


class EvidenceIn(Strict):
    bank_id: Optional[UUID] = None
    actor: str = Field(min_length=1, max_length=255)
    kind: str = Field(min_length=1, max_length=40)
    subject: str = Field(min_length=1, max_length=512)
    body: Dict[str, Any] = Field(default_factory=dict)


class DecisionIn(Strict):
    minute: datetime
    module: PolicyModule
    policy_id: Optional[UUID] = None
    subject: str = Field(max_length=255)
    decision: Literal["allow", "mask", "filter", "deny"]
    mode: Mode
    count: int = Field(ge=1)
    estimated_bytes: int = Field(0, ge=0)
    estimated_usd: float = Field(0, ge=0)


class DecisionsIn(Strict):
    bank_id: Optional[UUID] = None
    decisions: List[DecisionIn] = Field(max_length=5000)


PolicyRule = Union[CostRule, AccessRule, ResidencyRule]
