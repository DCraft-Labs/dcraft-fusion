"""add connect_reloads (what a reload removed from a copy)

Revision ID: o1a000000006
Revises: o1a000000005
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000006"
down_revision = "o1a000000005"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS connect_reloads (
        connection_id UUID NOT NULL,
        table_ref VARCHAR(512) NOT NULL,
        removed BIGINT DEFAULT 0 NOT NULL,
        kept_because TEXT DEFAULT '' NOT NULL,
        ended_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (connection_id, table_ref)
    )""")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS connect_reloads")
