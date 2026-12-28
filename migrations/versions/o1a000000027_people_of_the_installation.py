"""people who belong to the installation itself, not to one of its customers

Revision ID: o1a000000027
Revises: o1a000000026
Create Date: 2026-12-27
"""
from alembic import op

revision = "o1a000000027"
down_revision = "o1a000000026"
branch_labels = None
depends_on = None


def upgrade() -> None:
    # False for every account there is: an administrator has to say it for each person.
    op.execute("ALTER TABLE users ADD COLUMN IF NOT EXISTS of_installation BOOLEAN NOT NULL DEFAULT false")


def downgrade() -> None:
    op.execute("ALTER TABLE users DROP COLUMN IF EXISTS of_installation")
