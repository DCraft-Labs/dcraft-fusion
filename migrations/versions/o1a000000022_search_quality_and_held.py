"""AI search: a change of the index can switch by itself when the test questions are answered as well as before

Revision ID: o1a000000022
Revises: o1a000000021
Create Date: 2026-12-26
"""
from alembic import op

revision = "o1a000000022"
down_revision = "o1a000000021"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("ALTER TABLE search_model_changes ADD COLUMN IF NOT EXISTS switch_itself BOOLEAN NOT NULL DEFAULT false")


def downgrade() -> None:
    op.execute("ALTER TABLE search_model_changes DROP COLUMN IF EXISTS switch_itself")
