"""add capture_reloads (reloads the capture worker is asked to do)

Revision ID: m7a8b9c0d1e2
Revises: l6f7a8b9c0d1
Create Date: 2026-12-25
"""
from alembic import op

revision = "m7a8b9c0d1e2"
down_revision = "l6f7a8b9c0d1"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS capture_reloads (
        source_id UUID NOT NULL,
        reload_tag UUID NOT NULL,
        requested_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        requested_by UUID,
        PRIMARY KEY (source_id)
    )""")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS capture_reloads")
