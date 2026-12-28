"""bad values and broken links between tables

Revision ID: o1a000000025
Revises: o1a000000022
Create Date: 2026-12-26
"""
from alembic import op

revision = "o1a000000025"
down_revision = "o1a000000022"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("ALTER TABLE table_limits ADD COLUMN IF NOT EXISTS check_values BOOLEAN")
    op.execute("ALTER TABLE table_limits ADD COLUMN IF NOT EXISTS normal_values JSONB")
    op.execute("ALTER TABLE table_checks ADD COLUMN IF NOT EXISTS value_findings JSONB NOT NULL DEFAULT '[]'")
    op.execute("ALTER TABLE table_checks ADD COLUMN IF NOT EXISTS values_at TIMESTAMPTZ")
    op.execute("ALTER TABLE table_checks ADD COLUMN IF NOT EXISTS values_problem TEXT")
    op.execute("ALTER TABLE table_limits ADD COLUMN IF NOT EXISTS check_links BOOLEAN")
    op.execute("ALTER TABLE table_checks ADD COLUMN IF NOT EXISTS links_at TIMESTAMPTZ")
    op.execute("""CREATE TABLE IF NOT EXISTS table_links (
        table_link_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        sub_tenant_id UUID,
        connection_id UUID NOT NULL,
        child_table VARCHAR(512) NOT NULL,
        child_columns JSONB NOT NULL,
        parent_table VARCHAR(512) NOT NULL,
        parent_columns JSONB NOT NULL,
        origin VARCHAR(20) NOT NULL,
        state VARCHAR(20) NOT NULL DEFAULT 'proposed',
        wait_minutes INTEGER,
        orphan_rows BIGINT,
        rows_looked_at BIGINT,
        waiting JSONB NOT NULL DEFAULT '{}',
        examples JSONB NOT NULL DEFAULT '[]',
        problem TEXT,
        checked_at TIMESTAMPTZ,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now())""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS ux_table_links ON table_links "
               "(connection_id, child_table, (child_columns::text), parent_table, (parent_columns::text))")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS table_links")
    for table, column in (("table_checks", "values_problem"), ("table_checks", "values_at"), ("table_checks", "value_findings"),
                          ("table_limits", "normal_values"), ("table_limits", "check_values"),
                          ("table_limits", "check_links"), ("table_checks", "links_at")):
        op.execute(f"ALTER TABLE {table} DROP COLUMN IF EXISTS {column}")
