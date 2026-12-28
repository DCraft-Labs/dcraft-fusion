"""customers get a name

Revision ID: o1a000000017
Revises: o1a000000016
Create Date: 2026-12-26

Until now a customer was only the ID in bank_id. Rows keep that ID; an ID without a name here still works.
"""
from alembic import op

revision = "o1a000000017"
down_revision = "o1a000000016"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS customers (
        bank_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        name VARCHAR(255) NOT NULL,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now())""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS ux_customers_name ON customers (lower(name))")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS customers")
