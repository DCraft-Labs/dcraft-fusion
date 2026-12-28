"""add lake_table_facts and lake_retention (upkeep)

Revision ID: o1a000000001
Revises: n8b9c0d1e2f3
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000001"
down_revision = "n8b9c0d1e2f3"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"
OWNER = """bank_id UUID,
        sub_tenant_id UUID,
        created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"""


def upgrade() -> None:
    op.execute(f"""CREATE TABLE IF NOT EXISTS lake_table_facts (
        lake_table_facts_id UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY,
        destination_id UUID NOT NULL,
        table_ref VARCHAR(512) NOT NULL,
        columns JSONB DEFAULT '[]'::jsonb NOT NULL,
        key_columns JSONB DEFAULT '[]'::jsonb NOT NULL,
        notes JSONB DEFAULT '[]'::jsonb NOT NULL,
        positions JSONB DEFAULT '[]'::jsonb NOT NULL,
        waste JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        waste_at TIMESTAMP WITH TIME ZONE,
        {OWNER}
    )""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_lake_table_facts ON lake_table_facts "
               f"(coalesce(bank_id, '{NO_BANK}'::uuid), destination_id, table_ref)")
    op.execute(f"""CREATE TABLE IF NOT EXISTS lake_retention (
        lake_retention_id UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY,
        table_ref VARCHAR(512) NOT NULL,
        time_column VARCHAR(255),
        preview JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        preview_at TIMESTAMP WITH TIME ZONE,
        approved_days INTEGER,
        approved_destination_id UUID,
        approved_by UUID,
        approved_at TIMESTAMP WITH TIME ZONE,
        {OWNER}
    )""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_lake_retention ON lake_retention "
               f"(coalesce(bank_id, '{NO_BANK}'::uuid), table_ref)")
    for table in ("lake_table_facts", "lake_retention"):
        op.execute(f"CREATE INDEX IF NOT EXISTS ix_{table}_bank_id ON {table} (bank_id)")
        op.execute(f"CREATE INDEX IF NOT EXISTS ix_{table}_sub_tenant_id ON {table} (sub_tenant_id)")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS lake_retention")
    op.execute("DROP TABLE IF EXISTS lake_table_facts")
