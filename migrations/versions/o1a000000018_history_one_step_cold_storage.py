"""history of tables, several tables in one step, cheap storage (upkeep)

Revision ID: o1a000000018
Revises: o1a000000017
Create Date: 2026-12-26

Only adds. Without rows in the new tables everything works as before.
"""
from alembic import op

revision = "o1a000000018"
down_revision = "o1a000000017"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"
OWNER = """bank_id UUID,
        sub_tenant_id UUID,
        created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"""


def upgrade() -> None:
    op.execute(f"""CREATE TABLE IF NOT EXISTS lake_writer_options (
        connection_id UUID NOT NULL PRIMARY KEY,
        one_step BOOLEAN DEFAULT false NOT NULL,
        {OWNER}
    )""")
    op.execute(f"""CREATE TABLE IF NOT EXISTS lake_table_history (
        lake_table_history_id UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY,
        connection_id UUID NOT NULL,
        destination_id UUID NOT NULL,
        table_ref VARCHAR(512) NOT NULL,
        mode VARCHAR(10) DEFAULT 'off' NOT NULL,
        run INTEGER DEFAULT 1 NOT NULL,
        since TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        taken_run INTEGER DEFAULT 0 NOT NULL,
        taken_at TIMESTAMP WITH TIME ZONE,
        reload_due BOOLEAN DEFAULT false NOT NULL,
        settled_at TIMESTAMP WITH TIME ZONE,
        {OWNER},
        CONSTRAINT uq_lake_table_history UNIQUE (connection_id, table_ref),
        CONSTRAINT ck_lake_table_history_mode CHECK (mode IN ('off', 'beside', 'instead'))
    )""")
    op.execute(f"""CREATE TABLE IF NOT EXISTS lake_cold_storage (
        lake_cold_storage_id UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY,
        destination_id UUID NOT NULL,
        table_ref VARCHAR(512) NOT NULL,
        after_days INTEGER,
        storage_class VARCHAR(40),
        preview JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        preview_at TIMESTAMP WITH TIME ZONE,
        approved_days INTEGER,
        approved_class VARCHAR(40),
        approved_by UUID,
        approved_at TIMESTAMP WITH TIME ZONE,
        {OWNER}
    )""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_lake_cold_storage ON lake_cold_storage "
               f"(coalesce(bank_id, '{NO_BANK}'::uuid), destination_id, table_ref)")
    for table in ("lake_writer_options", "lake_table_history", "lake_cold_storage"):
        op.execute(f"CREATE INDEX IF NOT EXISTS ix_{table}_bank_id ON {table} (bank_id)")
        op.execute(f"CREATE INDEX IF NOT EXISTS ix_{table}_sub_tenant_id ON {table} (sub_tenant_id)")
    op.execute("ALTER TABLE lake_table_facts ADD COLUMN IF NOT EXISTS storage JSONB DEFAULT '{}'::jsonb NOT NULL")
    op.execute("ALTER TABLE lake_table_facts ADD COLUMN IF NOT EXISTS storage_at TIMESTAMP WITH TIME ZONE")


def downgrade() -> None:
    op.execute("ALTER TABLE lake_table_facts DROP COLUMN IF EXISTS storage_at")
    op.execute("ALTER TABLE lake_table_facts DROP COLUMN IF EXISTS storage")
    op.execute("DROP TABLE IF EXISTS lake_cold_storage")
    op.execute("DROP TABLE IF EXISTS lake_table_history")
    op.execute("DROP TABLE IF EXISTS lake_writer_options")
