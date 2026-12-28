"""add connector_states (saved positions of the connect service)

Revision ID: n8b9c0d1e2f3
Revises: m7a8b9c0d1e2
Create Date: 2026-12-25
"""
from alembic import op

revision = "n8b9c0d1e2f3"
down_revision = "m7a8b9c0d1e2"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS connector_states (
        source_id UUID NOT NULL,
        state JSONB DEFAULT '{}'::jsonb NOT NULL,
        epoch BIGINT DEFAULT 1 NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (source_id)
    )""")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS connector_states")
