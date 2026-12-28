"""add table owners, column lineage versions, data contracts and checks of transform steps

Revision ID: o1a000000011
Revises: o1a000000010
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000011"
down_revision = "o1a000000010"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"
TENANT = "bank_id UUID, sub_tenant_id UUID, created_by UUID"
STAMPS = "created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"

UP = [
    f"""CREATE TABLE IF NOT EXISTS table_owners (
        owner_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        table_ref VARCHAR(512) NOT NULL,
        user_id UUID NOT NULL,
        {TENANT}, {STAMPS}
    )""",
    f"CREATE UNIQUE INDEX IF NOT EXISTS uq_table_owners ON table_owners (coalesce(bank_id, '{NO_BANK}'::uuid), table_ref)",
    "CREATE INDEX IF NOT EXISTS ix_table_owners_user_id ON table_owners (user_id)",
    "CREATE INDEX IF NOT EXISTS ix_table_owners_bank_id ON table_owners (bank_id)",
    "CREATE INDEX IF NOT EXISTS ix_table_owners_sub_tenant_id ON table_owners (sub_tenant_id)",
    """CREATE TABLE IF NOT EXISTS lineage_versions (
        version_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        bank_id UUID,
        stream_id UUID NOT NULL,
        connection_id UUID NOT NULL,
        digest VARCHAR(64) NOT NULL,
        body JSONB NOT NULL,
        valid_from TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        valid_to TIMESTAMP WITH TIME ZONE
    )""",
    "CREATE UNIQUE INDEX IF NOT EXISTS uq_lineage_versions_now ON lineage_versions (stream_id) WHERE valid_to IS NULL",
    "CREATE INDEX IF NOT EXISTS ix_lineage_versions_bank ON lineage_versions (bank_id, valid_from)",
    f"""CREATE TABLE IF NOT EXISTS data_contracts (
        contract_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        stream_id UUID NOT NULL UNIQUE REFERENCES streams (stream_id) ON DELETE CASCADE,
        connection_id UUID NOT NULL,
        number INTEGER DEFAULT 1 NOT NULL,
        enabled BOOLEAN DEFAULT true NOT NULL,
        body JSONB NOT NULL,
        {TENANT}, {STAMPS}
    )""",
    "CREATE INDEX IF NOT EXISTS ix_data_contracts_connection_id ON data_contracts (connection_id)",
    "CREATE INDEX IF NOT EXISTS ix_data_contracts_bank_id ON data_contracts (bank_id)",
    "CREATE INDEX IF NOT EXISTS ix_data_contracts_sub_tenant_id ON data_contracts (sub_tenant_id)",
    """CREATE TABLE IF NOT EXISTS data_contract_versions (
        contract_id UUID NOT NULL REFERENCES data_contracts (contract_id) ON DELETE CASCADE,
        number INTEGER NOT NULL,
        enabled BOOLEAN NOT NULL,
        body JSONB NOT NULL,
        reason TEXT DEFAULT '' NOT NULL,
        created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (contract_id, number)
    )""",
    """CREATE TABLE IF NOT EXISTS data_contract_counts (
        contract_id UUID NOT NULL REFERENCES data_contracts (contract_id) ON DELETE CASCADE,
        number INTEGER NOT NULL,
        rule_id VARCHAR(300) NOT NULL,
        day DATE NOT NULL,
        rows BIGINT DEFAULT 0 NOT NULL,
        last_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (contract_id, number, rule_id, day)
    )""",
    """CREATE TABLE IF NOT EXISTS data_contract_readers (
        connection_id UUID PRIMARY KEY,
        digest VARCHAR(64) NOT NULL,
        waiting JSONB DEFAULT '[]'::jsonb NOT NULL,
        seen_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL
    )""",
    f"""CREATE TABLE IF NOT EXISTS transform_checks (
        check_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        connection_id UUID NOT NULL,
        source_schema VARCHAR(255) NOT NULL,
        source_table VARCHAR(255) NOT NULL,
        digest VARCHAR(64) NOT NULL,
        status VARCHAR(20) NOT NULL,
        findings JSONB DEFAULT '[]'::jsonb NOT NULL,
        sample_rows INTEGER DEFAULT 0 NOT NULL,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        confirmed_by UUID,
        confirmed_at TIMESTAMP WITH TIME ZONE,
        used_at TIMESTAMP WITH TIME ZONE,
        {TENANT},
        CONSTRAINT ck_transform_checks_status CHECK (status in ('passed','needs_person','confirmed','refused'))
    )""",
    "CREATE INDEX IF NOT EXISTS ix_transform_checks_digest ON transform_checks (connection_id, digest, created_at)",
    "CREATE INDEX IF NOT EXISTS ix_transform_checks_bank_id ON transform_checks (bank_id)",
    "CREATE INDEX IF NOT EXISTS ix_transform_checks_sub_tenant_id ON transform_checks (sub_tenant_id)",
]
TABLES = ["transform_checks", "data_contract_readers", "data_contract_counts", "data_contract_versions", "data_contracts",
          "lineage_versions", "table_owners"]


def upgrade() -> None:
    for statement in UP:
        op.execute(statement)


def downgrade() -> None:
    for name in TABLES:
        op.execute(f"DROP TABLE IF EXISTS {name}")
