"""find the failed sign-ins of an address quickly

Revision ID: o1a000000012
Revises: o1a000000011
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000012"
down_revision = "o1a000000011"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("CREATE INDEX IF NOT EXISTS ix_audit_logs_failed_sign_ins ON audit_logs (ip_address, created_at) WHERE action = 'login_failed'")


def downgrade() -> None:
    op.execute("DROP INDEX IF EXISTS ix_audit_logs_failed_sign_ins")
