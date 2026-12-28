"""add platform tables (upkeep, privacy, cost, access, residency)

Revision ID: i3c4d5e6f7a8
Revises: h2b3c4d5e6f7
Create Date: 2026-12-24

The statements are written out rather than taken from the models, so a later model change
cannot alter what this revision does. Safe to run again.
"""
from alembic import op

revision = "i3c4d5e6f7a8"
down_revision = "h2b3c4d5e6f7"
branch_labels = None
depends_on = None

TABLES = ['module_settings', 'table_schemas', 'column_tags', 'table_rules', 'agents', 'policies', 'legal_holds', 'erasure_requests', 'suppressed_people', 'key_references', 'evidence', 'evidence_heads', 'platform_jobs', 'lake_table_stats', 'warehouse_queries', 'query_decisions', 'findings']

STATEMENTS = [
    """CREATE TABLE IF NOT EXISTS module_settings (
        module_setting_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        module VARCHAR(30) NOT NULL, 
        enabled BOOLEAN DEFAULT false NOT NULL, 
        options JSONB DEFAULT '{}'::jsonb NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (module_setting_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_module_settings_bank_id ON module_settings (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_module_settings_sub_tenant_id ON module_settings (sub_tenant_id)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_module_settings ON module_settings (coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid), module)""",
    """CREATE TABLE IF NOT EXISTS table_schemas (
        schema_id BIGSERIAL NOT NULL, 
        connection_id UUID NOT NULL, 
        source_schema VARCHAR(255) NOT NULL, 
        source_table VARCHAR(255) NOT NULL, 
        fingerprint VARCHAR(64) NOT NULL, 
        columns JSONB DEFAULT '[]'::jsonb NOT NULL, 
        primary_keys JSONB DEFAULT '[]'::jsonb NOT NULL, 
        valid_from JSONB, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (schema_id), 
        CONSTRAINT uq_table_schemas UNIQUE (connection_id, source_schema, source_table, fingerprint)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_table_schemas_bank_id ON table_schemas (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_table_schemas_connection_id ON table_schemas (connection_id)""",
    """CREATE INDEX IF NOT EXISTS ix_table_schemas_sub_tenant_id ON table_schemas (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS column_tags (
        column_tag_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        table_ref VARCHAR(512) NOT NULL, 
        column_name VARCHAR(255) NOT NULL, 
        tag VARCHAR(50) NOT NULL, 
        kind VARCHAR(50), 
        set_by VARCHAR(20) DEFAULT 'person' NOT NULL, 
        confidence FLOAT, 
        confirmed BOOLEAN DEFAULT false NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (column_tag_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_column_tags_bank_id ON column_tags (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_column_tags_sub_tenant_id ON column_tags (sub_tenant_id)""",
    """CREATE INDEX IF NOT EXISTS ix_column_tags_table_ref ON column_tags (table_ref)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_column_tags ON column_tags (coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid), table_ref, column_name, tag)""",
    """CREATE TABLE IF NOT EXISTS table_rules (
        table_rule_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        table_ref VARCHAR(512) NOT NULL, 
        connection_id UUID, 
        destination_id UUID, 
        person_key VARCHAR(255), 
        region VARCHAR(30), 
        retention_days INTEGER, 
        upkeep JSONB DEFAULT '{}'::jsonb NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (table_rule_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_table_rules_bank_id ON table_rules (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_table_rules_connection_id ON table_rules (connection_id)""",
    """CREATE INDEX IF NOT EXISTS ix_table_rules_destination_id ON table_rules (destination_id)""",
    """CREATE INDEX IF NOT EXISTS ix_table_rules_sub_tenant_id ON table_rules (sub_tenant_id)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_table_rules ON table_rules (coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid), table_ref)""",
    """CREATE TABLE IF NOT EXISTS agents (
        agent_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        name VARCHAR(255) NOT NULL, 
        external_subject VARCHAR(255) NOT NULL, 
        owner_user_id UUID NOT NULL, 
        purpose TEXT, 
        status VARCHAR(20) DEFAULT 'active' NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (agent_id), 
        CONSTRAINT ck_agents_status CHECK (status in ('active','disabled'))
    )""",
    """CREATE INDEX IF NOT EXISTS ix_agents_bank_id ON agents (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_agents_sub_tenant_id ON agents (sub_tenant_id)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_agents_subject ON agents (coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid), external_subject)""",
    """CREATE TABLE IF NOT EXISTS policies (
        policy_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        module VARCHAR(30) NOT NULL, 
        name VARCHAR(255) NOT NULL, 
        scope JSONB DEFAULT '{}'::jsonb NOT NULL, 
        rule JSONB DEFAULT '{}'::jsonb NOT NULL, 
        mode VARCHAR(20) DEFAULT 'watch' NOT NULL, 
        version INTEGER DEFAULT 1 NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (policy_id), 
        CONSTRAINT ck_policies_mode CHECK (mode in ('off','watch','enforce')), 
        CONSTRAINT ck_policies_module CHECK (module in ('cost','access','residency'))
    )""",
    """CREATE INDEX IF NOT EXISTS ix_policies_bank_id ON policies (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_policies_module ON policies (module)""",
    """CREATE INDEX IF NOT EXISTS ix_policies_sub_tenant_id ON policies (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS legal_holds (
        legal_hold_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        reason TEXT NOT NULL, 
        table_ref VARCHAR(512), 
        person_hash VARCHAR(64), 
        starts_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        ends_at TIMESTAMP WITH TIME ZONE, 
        requested_by UUID NOT NULL, 
        release_requested_by UUID, 
        released_by UUID, 
        released_at TIMESTAMP WITH TIME ZONE, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (legal_hold_id), 
        CONSTRAINT ck_legal_holds_two_people CHECK (released_by is null or (release_requested_by is not null and released_by <> release_requested_by))
    )""",
    """CREATE INDEX IF NOT EXISTS ix_legal_holds_bank_id ON legal_holds (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_legal_holds_person_hash ON legal_holds (person_hash)""",
    """CREATE INDEX IF NOT EXISTS ix_legal_holds_sub_tenant_id ON legal_holds (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS erasure_requests (
        erasure_request_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        person_encrypted TEXT, 
        person_hash VARCHAR(64) NOT NULL, 
        status VARCHAR(30) DEFAULT 'requested' NOT NULL, 
        deadline TIMESTAMP WITH TIME ZONE NOT NULL, 
        requested_by UUID NOT NULL, 
        approved_by UUID, 
        approved_at TIMESTAMP WITH TIME ZONE, 
        closed_at TIMESTAMP WITH TIME ZONE, 
        plan JSONB DEFAULT '{}'::jsonb NOT NULL, 
        result JSONB DEFAULT '{}'::jsonb NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (erasure_request_id), 
        CONSTRAINT ck_erasure_two_people CHECK (approved_by is null or approved_by <> requested_by), 
        CONSTRAINT ck_erasure_status CHECK (status in ('requested','approved','blocked_by_hold','running','verifying','completed','failed','rejected'))
    )""",
    """CREATE INDEX IF NOT EXISTS ix_erasure_requests_bank_id ON erasure_requests (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_erasure_requests_person_hash ON erasure_requests (person_hash)""",
    """CREATE INDEX IF NOT EXISTS ix_erasure_requests_status ON erasure_requests (status)""",
    """CREATE INDEX IF NOT EXISTS ix_erasure_requests_sub_tenant_id ON erasure_requests (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS suppressed_people (
        suppressed_person_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        connection_id UUID NOT NULL, 
        table_ref VARCHAR(512) NOT NULL, 
        person_hash VARCHAR(64) NOT NULL, 
        erased_at_pos JSONB, 
        erasure_request_id UUID, 
        released_by UUID, 
        released_at TIMESTAMP WITH TIME ZONE, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (suppressed_person_id), 
        CONSTRAINT uq_suppressed_people UNIQUE (connection_id, table_ref, person_hash)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_suppressed_people_bank_id ON suppressed_people (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_suppressed_people_connection_id ON suppressed_people (connection_id)""",
    """CREATE INDEX IF NOT EXISTS ix_suppressed_people_sub_tenant_id ON suppressed_people (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS key_references (
        key_reference_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        purpose VARCHAR(50) NOT NULL, 
        provider VARCHAR(30) NOT NULL, 
        address VARCHAR(1024) NOT NULL, 
        active BOOLEAN DEFAULT true NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (key_reference_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_key_references_bank_id ON key_references (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_key_references_sub_tenant_id ON key_references (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS evidence (
        chain_id UUID NOT NULL, 
        seq BIGINT NOT NULL, 
        at TIMESTAMP WITH TIME ZONE NOT NULL, 
        actor VARCHAR(255) NOT NULL, 
        kind VARCHAR(40) NOT NULL, 
        subject VARCHAR(512) NOT NULL, 
        body TEXT NOT NULL, 
        prev_hash VARCHAR(64) NOT NULL, 
        hash VARCHAR(64) NOT NULL, 
        PRIMARY KEY (chain_id, seq)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_evidence_at ON evidence (at)""",
    """CREATE INDEX IF NOT EXISTS ix_evidence_kind ON evidence (kind)""",
    """CREATE INDEX IF NOT EXISTS ix_evidence_subject ON evidence (subject)""",
    """CREATE TABLE IF NOT EXISTS evidence_heads (
        chain_id UUID NOT NULL, 
        seq BIGINT DEFAULT 0 NOT NULL, 
        hash VARCHAR(64) NOT NULL, 
        PRIMARY KEY (chain_id)
    )""",
    """CREATE TABLE IF NOT EXISTS platform_jobs (
        job_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        module VARCHAR(30) NOT NULL, 
        kind VARCHAR(50) NOT NULL, 
        connection_id UUID, 
        destination_id UUID, 
        table_ref VARCHAR(512), 
        payload JSONB DEFAULT '{}'::jsonb NOT NULL, 
        status VARCHAR(20) DEFAULT 'queued' NOT NULL, 
        priority INTEGER DEFAULT 100 NOT NULL, 
        not_before TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        attempts INTEGER DEFAULT 0 NOT NULL, 
        max_attempts INTEGER DEFAULT 5 NOT NULL, 
        lock_key VARCHAR(600), 
        dedupe_key VARCHAR(600), 
        claimed_by VARCHAR(255), 
        lease_until TIMESTAMP WITH TIME ZONE, 
        finished_at TIMESTAMP WITH TIME ZONE, 
        result JSONB DEFAULT '{}'::jsonb NOT NULL, 
        error TEXT, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (job_id), 
        CONSTRAINT ck_platform_jobs_status CHECK (status in ('queued','running','succeeded','failed','cancelled'))
    )""",
    """CREATE INDEX IF NOT EXISTS ix_platform_jobs_bank_id ON platform_jobs (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_platform_jobs_connection_id ON platform_jobs (connection_id)""",
    """CREATE INDEX IF NOT EXISTS ix_platform_jobs_module ON platform_jobs (module)""",
    """CREATE INDEX IF NOT EXISTS ix_platform_jobs_status ON platform_jobs (status)""",
    """CREATE INDEX IF NOT EXISTS ix_platform_jobs_sub_tenant_id ON platform_jobs (sub_tenant_id)""",
    """CREATE INDEX IF NOT EXISTS ix_platform_jobs_table_ref ON platform_jobs (table_ref)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_platform_jobs_dedupe ON platform_jobs (dedupe_key) WHERE status in ('queued','running')""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_platform_jobs_lock ON platform_jobs (lock_key) WHERE status = 'running'""",
    """CREATE TABLE IF NOT EXISTS lake_table_stats (
        lake_table_stat_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        destination_id UUID, 
        table_ref VARCHAR(512) NOT NULL, 
        format_version INTEGER, 
        snapshot_id BIGINT, 
        row_count BIGINT, 
        total_bytes BIGINT, 
        data_files INTEGER, 
        small_files INTEGER, 
        delete_files INTEGER, 
        snapshots INTEGER, 
        partition_columns JSONB DEFAULT '[]'::jsonb NOT NULL, 
        column_bytes JSONB DEFAULT '{}'::jsonb NOT NULL, 
        health VARCHAR(20), 
        measured_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (lake_table_stat_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_lake_table_stats_bank_id ON lake_table_stats (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_lake_table_stats_sub_tenant_id ON lake_table_stats (sub_tenant_id)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_lake_table_stats ON lake_table_stats (coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(destination_id, '00000000-0000-0000-0000-000000000000'::uuid), table_ref)""",
    """CREATE TABLE IF NOT EXISTS warehouse_queries (
        warehouse_query_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        engine VARCHAR(30) NOT NULL, 
        external_id VARCHAR(255) NOT NULL, 
        started_at TIMESTAMP WITH TIME ZONE NOT NULL, 
        subject VARCHAR(255), 
        fingerprint VARCHAR(64) NOT NULL, 
        sql_shape TEXT, 
        duration_ms BIGINT, 
        bytes_scanned BIGINT, 
        cost_usd FLOAT, 
        waste JSONB DEFAULT '[]'::jsonb NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (warehouse_query_id), 
        CONSTRAINT uq_warehouse_queries UNIQUE (engine, external_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_warehouse_queries_bank_id ON warehouse_queries (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_warehouse_queries_fingerprint ON warehouse_queries (fingerprint)""",
    """CREATE INDEX IF NOT EXISTS ix_warehouse_queries_started_at ON warehouse_queries (started_at)""",
    """CREATE INDEX IF NOT EXISTS ix_warehouse_queries_sub_tenant_id ON warehouse_queries (sub_tenant_id)""",
    """CREATE INDEX IF NOT EXISTS ix_warehouse_queries_subject ON warehouse_queries (subject)""",
    """CREATE TABLE IF NOT EXISTS query_decisions (
        query_decision_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        minute TIMESTAMP WITH TIME ZONE NOT NULL, 
        module VARCHAR(30) NOT NULL, 
        policy_id UUID, 
        subject VARCHAR(255) NOT NULL, 
        decision VARCHAR(20) NOT NULL, 
        mode VARCHAR(20) NOT NULL, 
        count BIGINT DEFAULT 0 NOT NULL, 
        estimated_bytes BIGINT DEFAULT 0 NOT NULL, 
        estimated_usd FLOAT DEFAULT 0 NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (query_decision_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_query_decisions_bank_id ON query_decisions (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_query_decisions_minute ON query_decisions (minute)""",
    """CREATE INDEX IF NOT EXISTS ix_query_decisions_module_minute ON query_decisions (module, minute)""",
    """CREATE INDEX IF NOT EXISTS ix_query_decisions_sub_tenant_id ON query_decisions (sub_tenant_id)""",
    """CREATE TABLE IF NOT EXISTS findings (
        finding_id UUID DEFAULT uuid_generate_v4() NOT NULL, 
        module VARCHAR(30) NOT NULL, 
        kind VARCHAR(50) NOT NULL, 
        severity VARCHAR(20) NOT NULL, 
        subject VARCHAR(512) NOT NULL, 
        title VARCHAR(500) NOT NULL, 
        detail JSONB DEFAULT '{}'::jsonb NOT NULL, 
        status VARCHAR(20) DEFAULT 'open' NOT NULL, 
        dedupe_key VARCHAR(255) NOT NULL, 
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, 
        bank_id UUID, 
        sub_tenant_id UUID, 
        created_by UUID, 
        PRIMARY KEY (finding_id)
    )""",
    """CREATE INDEX IF NOT EXISTS ix_findings_bank_id ON findings (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_findings_module ON findings (module)""",
    """CREATE INDEX IF NOT EXISTS ix_findings_status ON findings (status)""",
    """CREATE INDEX IF NOT EXISTS ix_findings_sub_tenant_id ON findings (sub_tenant_id)""",
    """CREATE UNIQUE INDEX IF NOT EXISTS uq_findings ON findings (coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid), module, dedupe_key)""",
]

# The database itself refuses to change or remove evidence.
EVIDENCE_GUARD = """
CREATE OR REPLACE FUNCTION evidence_is_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'evidence is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS evidence_no_change ON evidence;
CREATE TRIGGER evidence_no_change BEFORE UPDATE OR DELETE ON evidence
    FOR EACH ROW EXECUTE FUNCTION evidence_is_append_only();
DROP TRIGGER IF EXISTS evidence_no_truncate ON evidence;
CREATE TRIGGER evidence_no_truncate BEFORE TRUNCATE ON evidence
    FOR EACH STATEMENT EXECUTE FUNCTION evidence_is_append_only();
"""

PERMISSIONS = """
INSERT INTO permissions (permission_name, display_name, description, resource, action) VALUES
    ('platform:write', 'Change platform rules', 'Edit modules, policies, tags, table rules and agents', 'platform', 'update'),
    ('privacy:request', 'Request erasure', 'Ask for a person to be erased, or for a legal hold', 'privacy', 'create'),
    ('privacy:approve', 'Approve erasure', 'Approve an erasure or the release of a legal hold', 'privacy', 'execute')
ON CONFLICT (permission_name) DO NOTHING;
"""


def upgrade() -> None:
    op.execute('CREATE EXTENSION IF NOT EXISTS "uuid-ossp"')
    for statement in STATEMENTS:
        op.execute(statement)
    op.execute(EVIDENCE_GUARD)
    op.execute(PERMISSIONS)


def downgrade() -> None:
    op.execute("DELETE FROM permissions WHERE permission_name IN ('platform:write','privacy:request','privacy:approve')")
    for table in reversed(TABLES):
        op.execute(f"DROP TABLE IF EXISTS {table}")
    op.execute("DROP FUNCTION IF EXISTS evidence_is_append_only()")
