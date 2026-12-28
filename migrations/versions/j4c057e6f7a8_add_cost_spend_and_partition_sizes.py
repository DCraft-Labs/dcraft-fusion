"""add daily spend, partition sizes and the facts behind the waste report (cost)

Revision ID: j4c057e6f7a8
Revises: i3c4d5e6f7a8
Create Date: 2026-12-24
"""
from alembic import op

revision = "j4c057e6f7a8"
down_revision = "i3c4d5e6f7a8"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"

STATEMENTS = [
    """ALTER TABLE lake_table_stats
        ADD COLUMN IF NOT EXISTS partitions JSONB DEFAULT '[]'::jsonb NOT NULL,
        ADD COLUMN IF NOT EXISTS partitions_complete BOOLEAN DEFAULT false NOT NULL""",
    """ALTER TABLE warehouse_queries
        ADD COLUMN IF NOT EXISTS text_hash VARCHAR(64),
        ADD COLUMN IF NOT EXISTS failed BOOLEAN DEFAULT false NOT NULL,
        ADD COLUMN IF NOT EXISTS units FLOAT,
        ADD COLUMN IF NOT EXISTS readable BOOLEAN DEFAULT false NOT NULL,
        ADD COLUMN IF NOT EXISTS tables JSONB DEFAULT '[]'::jsonb NOT NULL,
        ADD COLUMN IF NOT EXISTS waste_usd FLOAT DEFAULT 0 NOT NULL""",
    """CREATE INDEX IF NOT EXISTS ix_warehouse_queries_text_hash ON warehouse_queries (text_hash, started_at)""",
    """CREATE TABLE IF NOT EXISTS cost_spend (
        cost_spend_id UUID DEFAULT uuid_generate_v4() NOT NULL,
        day DATE NOT NULL,
        subject VARCHAR(255) NOT NULL,
        engine VARCHAR(30) NOT NULL,
        instance VARCHAR(64) NOT NULL,
        usd FLOAT DEFAULT 0 NOT NULL,
        queries BIGINT DEFAULT 0 NOT NULL,
        unestimated BIGINT DEFAULT 0 NOT NULL,
        bank_id UUID,
        sub_tenant_id UUID,
        created_by UUID,
        PRIMARY KEY (cost_spend_id)
    )""",
    f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_cost_spend ON cost_spend
        (coalesce(bank_id, '{NO_BANK}'::uuid), day, subject, engine, instance)""",
    """CREATE INDEX IF NOT EXISTS ix_cost_spend_bank_id ON cost_spend (bank_id)""",
    """CREATE INDEX IF NOT EXISTS ix_cost_spend_sub_tenant_id ON cost_spend (sub_tenant_id)""",
]


def upgrade() -> None:
    for statement in STATEMENTS:
        op.execute(statement)


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS cost_spend")
    op.execute("DROP INDEX IF EXISTS ix_warehouse_queries_text_hash")
    for column in ("text_hash", "failed", "units", "readable", "tables", "waste_usd"):
        op.execute(f"ALTER TABLE warehouse_queries DROP COLUMN IF EXISTS {column}")
    for column in ("partitions", "partitions_complete"):
        op.execute(f"ALTER TABLE lake_table_stats DROP COLUMN IF EXISTS {column}")
