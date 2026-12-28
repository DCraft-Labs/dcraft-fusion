"""add suppression_checks (privacy)

Revision ID: j4d5e6f7a8b9
Revises: i3c4d5e6f7a8
Create Date: 2026-12-24
"""
from alembic import op

revision = "j4d5e6f7a8b9"
down_revision = "i3c4d5e6f7a8"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS suppression_checks (
        connection_id UUID NOT NULL,
        reader VARCHAR(255) NOT NULL,
        checked_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (connection_id)
    )""")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS suppression_checks")
