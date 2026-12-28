"""Shared tables for the platform modules: upkeep (#7), privacy (#3), cost (#1),
access (#5) and residency (#9).

``contract/README.md`` explains what each table means and which module writes it.
Tables are named by ``table_ref``: lower-case ``schema.table`` as it appears in the lake.
"""
from sqlalchemy import (
    BigInteger, Boolean, CheckConstraint, Column, Date, DateTime, Float, Index, Integer,
    String, Text, UniqueConstraint, text,
)
from sqlalchemy.dialects.postgresql import JSONB, UUID
from sqlalchemy.orm import deferred

from app.models.base import BaseModel, MultiTenancyMixin, TimestampMixin

MODULES = ("upkeep", "privacy", "cost", "access", "residency")
NO_BANK = "00000000-0000-0000-0000-000000000000"


def _pk():
    return Column(UUID(as_uuid=True), primary_key=True, server_default=text("uuid_generate_v4()"))


def _json(default: str = "{}"):
    return Column(JSONB, nullable=False, server_default=text(f"'{default}'::jsonb"))


class ModuleSetting(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Whether a module is on for a customer, and its options."""

    __tablename__ = "module_settings"
    module_setting_id = _pk()
    module = Column(String(30), nullable=False)
    enabled = Column(Boolean, nullable=False, server_default=text("false"))
    options = _json()
    __table_args__ = (
        Index("uq_module_settings", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "module", unique=True),
    )


class TableSchema(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Column list of one version of a source table. ``schema_id`` travels in event format 2."""

    __tablename__ = "table_schemas"
    schema_id = Column(BigInteger, primary_key=True, autoincrement=True)
    connection_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    source_schema = Column(String(255), nullable=False)
    source_table = Column(String(255), nullable=False)
    fingerprint = Column(String(64), nullable=False)
    columns = _json("[]")  # [{name, type, nullable, precision, scale}]
    primary_keys = _json("[]")
    valid_from = Column(JSONB, nullable=True)  # {epoch, pos}
    __table_args__ = (
        UniqueConstraint("connection_id", "source_schema", "source_table", "fingerprint", name="uq_table_schemas"),
    )


class ColumnTag(BaseModel, TimestampMixin, MultiTenancyMixin):
    """What a column holds. A detector suggests; a person confirms."""

    __tablename__ = "column_tags"
    column_tag_id = _pk()
    table_ref = Column(String(512), nullable=False, index=True)
    column_name = Column(String(255), nullable=False)
    tag = Column(String(50), nullable=False)  # personal | sensitive | financial | none
    kind = Column(String(50), nullable=True)  # email, phone, aadhaar, pan, name, address ...
    set_by = Column(String(20), nullable=False, server_default=text("'person'"))
    confidence = Column(Float, nullable=True)
    confirmed = Column(Boolean, nullable=False, server_default=text("false"))
    __table_args__ = (
        Index("uq_column_tags", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"),
              "table_ref", "column_name", "tag", unique=True),
    )


class TableRule(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Per-table facts the modules need: person key, region, retention, upkeep settings."""

    __tablename__ = "table_rules"
    table_rule_id = _pk()
    table_ref = Column(String(512), nullable=False)
    connection_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    destination_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    person_key = Column(String(255), nullable=True)
    region = Column(String(30), nullable=True)
    retention_days = Column(Integer, nullable=True)
    upkeep = _json()
    sealed = _json()  # {"columns": [...], "hashed": [...]}: stored encrypted with a key per person (app/services/keys)
    __table_args__ = (
        Index("uq_table_rules", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "table_ref", unique=True),
    )


class Agent(BaseModel, TimestampMixin, MultiTenancyMixin):
    """An AI agent and the person responsible for it. People stay in ``users``."""

    __tablename__ = "agents"
    agent_id = _pk()
    name = Column(String(255), nullable=False)
    external_subject = Column(String(255), nullable=False)  # the JWT/OIDC subject seen by the gateways
    owner_user_id = Column(UUID(as_uuid=True), nullable=False)
    purpose = Column(Text, nullable=True)
    status = Column(String(20), nullable=False, server_default=text("'active'"))
    __table_args__ = (
        Index("uq_agents_subject", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "external_subject", unique=True),
        CheckConstraint("status in ('active','disabled')", name="ck_agents_status"),
    )


class Policy(BaseModel, TimestampMixin, MultiTenancyMixin):
    """One rule of the cost, access or residency module. Shapes: ``app/schemas/platform.py``."""

    __tablename__ = "policies"
    policy_id = _pk()
    module = Column(String(30), nullable=False, index=True)
    name = Column(String(255), nullable=False)
    scope = _json()
    rule = _json()
    mode = Column(String(20), nullable=False, server_default=text("'watch'"))
    version = Column(Integer, nullable=False, server_default=text("1"))
    __table_args__ = (
        CheckConstraint("mode in ('off','watch','enforce')", name="ck_policies_mode"),
        CheckConstraint("module in ('cost','access','residency')", name="ck_policies_module"),
    )


class LegalHold(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Blocks erasure. Releasing one takes two different people."""

    __tablename__ = "legal_holds"
    legal_hold_id = _pk()
    reason = Column(Text, nullable=False)
    table_ref = Column(String(512), nullable=True)  # null = every table
    person_hash = Column(String(64), nullable=True, index=True)  # null = every person
    starts_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    ends_at = Column(DateTime(timezone=True), nullable=True)
    requested_by = Column(UUID(as_uuid=True), nullable=False)
    release_requested_by = Column(UUID(as_uuid=True), nullable=True)
    released_by = Column(UUID(as_uuid=True), nullable=True)
    released_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        CheckConstraint(
            "released_by is null or (release_requested_by is not null and released_by <> release_requested_by)",
            name="ck_legal_holds_two_people"),
    )


class ErasureRequest(BaseModel, TimestampMixin, MultiTenancyMixin):
    """One person's request to be erased. ``person_encrypted`` is wiped when it closes."""

    __tablename__ = "erasure_requests"
    erasure_request_id = _pk()
    person_encrypted = Column(Text, nullable=True)
    person_hash = Column(String(64), nullable=False, index=True)
    status = Column(String(30), nullable=False, server_default=text("'requested'"), index=True)
    deadline = Column(DateTime(timezone=True), nullable=False)
    requested_by = Column(UUID(as_uuid=True), nullable=False)
    approved_by = Column(UUID(as_uuid=True), nullable=True)
    approved_at = Column(DateTime(timezone=True), nullable=True)
    closed_at = Column(DateTime(timezone=True), nullable=True)
    plan = _json()
    result = _json()
    __table_args__ = (
        CheckConstraint("approved_by is null or approved_by <> requested_by", name="ck_erasure_two_people"),
        CheckConstraint(
            "status in ('requested','approved','blocked_by_hold','running','verifying','completed','failed','rejected')",
            name="ck_erasure_status"),
    )


class SuppressedPerson(BaseModel, TimestampMixin, MultiTenancyMixin):
    """The "do not load again" list, read by the Go sink. Holds keyed hashes only."""

    __tablename__ = "suppressed_people"
    suppressed_person_id = _pk()
    connection_id = Column(UUID(as_uuid=True), nullable=False, index=True)
    table_ref = Column(String(512), nullable=False)
    person_hash = Column(String(64), nullable=False)
    person_column = Column(String(255), nullable=True)  # the column of the table that the hash was made from
    # [{source_id, place, schema, table, field}]: where the table came from, and the field that held the person there
    sources = _json("[]")
    left_alone = _json("[]")  # tables from the same source that were not part of the erasure
    carried_from = Column(String(512), nullable=True)  # the source is loaded into this table since the erasure from that one
    erased_at_pos = Column(JSONB, nullable=True)  # {epoch, pos}
    erasure_request_id = Column(UUID(as_uuid=True), nullable=True)
    release_requested_by = Column(UUID(as_uuid=True), nullable=True)
    release_requested_at = Column(DateTime(timezone=True), nullable=True)
    released_by = Column(UUID(as_uuid=True), nullable=True)
    released_at = Column(DateTime(timezone=True), nullable=True)
    __table_args__ = (
        Index("uq_suppressed_people_of_a_bank", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "connection_id", "table_ref", "person_hash", unique=True),
    )


class KeyReference(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Where a key lives in the customer's key service. Never the key."""

    __tablename__ = "key_references"
    key_reference_id = _pk()
    purpose = Column(String(50), nullable=False)  # customer_data: protects the customer's data key (app/services/keys)
    provider = Column(String(30), nullable=False)  # aws_kms | gcp_kms | azure_kv | vault
    address = Column(String(1024), nullable=False)
    name = Column(String(255), nullable=False, server_default=text("''"))
    region = Column(String(60), nullable=True)
    login_encrypted = Column(Text, nullable=True)  # to the key service, with ENCRYPTION_KEY
    state = Column(String(20), nullable=False, server_default=text("'working'"))  # working | withdrawn | unreachable | forbidden
    reason = Column(Text, nullable=True)
    checked_at = Column(DateTime(timezone=True), nullable=True)
    active = Column(Boolean, nullable=False, server_default=text("true"))


class Evidence(BaseModel):
    """Append-only, hash-linked ledger. The database refuses edits (see the migration).

    Write only through ``app.services.platform.evidence.append``.
    """

    __tablename__ = "evidence"
    chain_id = Column(UUID(as_uuid=True), primary_key=True)  # bank_id, or NO_BANK
    seq = Column(BigInteger, primary_key=True, autoincrement=False)
    at = Column(DateTime(timezone=True), nullable=False, index=True)
    actor = Column(String(255), nullable=False)
    kind = Column(String(40), nullable=False, index=True)
    subject = Column(String(512), nullable=False, index=True)
    body = Column(Text, nullable=False)  # canonical JSON text: exactly what was hashed
    prev_hash = Column(String(64), nullable=False)
    hash = Column(String(64), nullable=False)


class EvidenceHead(BaseModel):
    """Last entry of each chain. Its row lock keeps ``seq`` free of gaps."""

    __tablename__ = "evidence_heads"
    chain_id = Column(UUID(as_uuid=True), primary_key=True)
    seq = Column(BigInteger, nullable=False, server_default=text("0"))
    hash = Column(String(64), nullable=False)


class PlatformJob(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Work for the Go ``lakeops`` service. Claimed with a lease through the internal API."""

    __tablename__ = "platform_jobs"
    job_id = _pk()
    module = Column(String(30), nullable=False, index=True)
    kind = Column(String(50), nullable=False)
    connection_id = Column(UUID(as_uuid=True), nullable=True, index=True)
    destination_id = Column(UUID(as_uuid=True), nullable=True)
    table_ref = Column(String(512), nullable=True, index=True)
    payload = _json()
    status = Column(String(20), nullable=False, server_default=text("'queued'"), index=True)
    priority = Column(Integer, nullable=False, server_default=text("100"))  # lower runs first
    not_before = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    attempts = Column(Integer, nullable=False, server_default=text("0"))
    max_attempts = Column(Integer, nullable=False, server_default=text("5"))
    lock_key = Column(String(600), nullable=True)  # one running job per key (normally one table)
    dedupe_key = Column(String(600), nullable=True)  # one open job per key
    claimed_by = Column(String(255), nullable=True)
    lease_until = Column(DateTime(timezone=True), nullable=True)
    finished_at = Column(DateTime(timezone=True), nullable=True)
    result = _json()
    error = Column(Text, nullable=True)
    __table_args__ = (
        CheckConstraint("status in ('queued','running','succeeded','failed','cancelled')", name="ck_platform_jobs_status"),
        Index("uq_platform_jobs_lock", "lock_key", unique=True, postgresql_where=text("status = 'running'")),
        Index("uq_platform_jobs_dedupe", "dedupe_key", unique=True,
              postgresql_where=text("status in ('queued','running')")),
    )


class LakeTableStat(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Latest health and size of a lake table. Feeds the upkeep page and cost estimates."""

    __tablename__ = "lake_table_stats"
    lake_table_stat_id = _pk()
    destination_id = Column(UUID(as_uuid=True), nullable=True)
    table_ref = Column(String(512), nullable=False)
    format_version = Column(Integer, nullable=True)
    snapshot_id = Column(BigInteger, nullable=True)
    row_count = Column(BigInteger, nullable=True)
    total_bytes = Column(BigInteger, nullable=True)
    data_files = Column(Integer, nullable=True)
    small_files = Column(Integer, nullable=True)
    delete_files = Column(Integer, nullable=True)
    snapshots = Column(Integer, nullable=True)
    partition_columns = _json("[]")
    column_bytes = _json()  # {column: bytes}
    # [{values: {column: "2026-12-01"}, bytes, rows}], largest first. Only values the contract allows.
    # Up to 2,000 entries, so it is read only by a query that asks for it.
    partitions = deferred(_json("[]"))
    partitions_complete = Column(Boolean, nullable=False, server_default=text("false"))
    health = Column(String(20), nullable=True)  # good | needs_work | bad
    measured_at = Column(DateTime(timezone=True), nullable=False, server_default=text("now()"))
    __table_args__ = (
        Index("uq_lake_table_stats", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"),
              text(f"coalesce(destination_id, '{NO_BANK}'::uuid)"), "table_ref", unique=True),
    )


class WarehouseQuery(BaseModel, MultiTenancyMixin):
    """Imported query history for the waste report. SQL is stored with literals removed."""

    __tablename__ = "warehouse_queries"
    warehouse_query_id = _pk()
    engine = Column(String(30), nullable=False)
    external_id = Column(String(255), nullable=False)
    started_at = Column(DateTime(timezone=True), nullable=False, index=True)
    subject = Column(String(255), nullable=True, index=True)
    fingerprint = Column(String(64), nullable=False, index=True)
    sql_shape = Column(Text, nullable=True)
    duration_ms = Column(BigInteger, nullable=True)
    bytes_scanned = Column(BigInteger, nullable=True)
    units = Column(Float, nullable=True)  # credits (Snowflake), DBUs (Databricks) or slot hours (BigQuery)
    bytes_billed = Column(BigInteger, nullable=True)  # BigQuery on demand; null = paid by slots
    role_name = Column(String(255), nullable=True)
    query_tag = Column(String(255), nullable=True)
    place = Column(String(255), nullable=True)  # warehouse or project it ran on
    cost_usd = Column(Float, nullable=True)
    failed = Column(Boolean, nullable=False, server_default=text("false"))
    text_hash = Column(String(64), nullable=True)  # keyed hash of the full text: finds identical queries
    readable = Column(Boolean, nullable=False, server_default=text("false"))
    tables = _json("[]")  # what policyd found: [{table, all_columns, partition_filter, ...}]
    waste = _json("[]")  # [{kind, reason, saving_usd}]; saving_usd is null when it cannot be worked out
    waste_usd = Column(Float, nullable=False, server_default=text("0"))
    __table_args__ = (
        UniqueConstraint("engine", "external_id", name="uq_warehouse_queries"),
        Index("ix_warehouse_queries_text_hash", "text_hash", "started_at"),
    )


class CostSpend(BaseModel, MultiTenancyMixin):
    """What each caller spent per day, by estimate. Every policyd copy writes its own totals."""

    __tablename__ = "cost_spend"
    cost_spend_id = _pk()
    day = Column(Date, nullable=False)
    subject = Column(String(255), nullable=False)
    engine = Column(String(100), nullable=False)
    instance = Column(String(64), nullable=False)
    usd = Column(Float, nullable=False, server_default=text("0"))
    queries = Column(BigInteger, nullable=False, server_default=text("0"))
    unestimated = Column(BigInteger, nullable=False, server_default=text("0"))
    __table_args__ = (
        Index("uq_cost_spend", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"),
              "day", "subject", "engine", "instance", unique=True),
    )


class QueryDecision(BaseModel, MultiTenancyMixin):
    """Gateway decisions summed per minute; denied and would-be-denied ones also go to evidence."""

    __tablename__ = "query_decisions"
    query_decision_id = _pk()
    minute = Column(DateTime(timezone=True), nullable=False, index=True)
    module = Column(String(30), nullable=False)
    policy_id = Column(UUID(as_uuid=True), nullable=True)
    subject = Column(String(255), nullable=False)
    decision = Column(String(20), nullable=False)
    mode = Column(String(20), nullable=False)
    count = Column(BigInteger, nullable=False, server_default=text("0"))
    estimated_bytes = Column(BigInteger, nullable=False, server_default=text("0"))
    estimated_usd = Column(Float, nullable=False, server_default=text("0"))
    __table_args__ = (Index("ix_query_decisions_module_minute", "module", "minute"),)


class Finding(BaseModel, TimestampMixin, MultiTenancyMixin):
    """Something a scan found: personal data in a column, a permission leak, a region breach."""

    __tablename__ = "findings"
    finding_id = _pk()
    module = Column(String(30), nullable=False, index=True)
    kind = Column(String(50), nullable=False)
    severity = Column(String(20), nullable=False)  # low | medium | high
    subject = Column(String(512), nullable=False)
    title = Column(String(500), nullable=False)
    detail = _json()  # facts only; never the personal value itself
    status = Column(String(20), nullable=False, server_default=text("'open'"), index=True)
    dedupe_key = Column(String(255), nullable=False)
    __table_args__ = (
        Index("uq_findings", text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "module", "dedupe_key", unique=True),
    )


PLATFORM_TABLES = [
    c.__table__ for c in (
        ModuleSetting, TableSchema, ColumnTag, TableRule, Agent, Policy, LegalHold, ErasureRequest,
        SuppressedPerson, KeyReference, Evidence, EvidenceHead, PlatformJob, LakeTableStat,
        WarehouseQuery, CostSpend, QueryDecision, Finding,
    )
]
