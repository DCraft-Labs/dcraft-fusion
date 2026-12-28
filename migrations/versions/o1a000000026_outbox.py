"""outbox tables, and the warning about large transactions

Revision ID: o1a000000026
Revises: o1a000000025
Create Date: 2026-12-26
"""
from alembic import op

revision = "o1a000000026"
down_revision = "o1a000000025"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS capture_outbox (
        stream_id UUID PRIMARY KEY,
        connection_id UUID NOT NULL,
        route_column VARCHAR(255) NOT NULL,
        payload_column VARCHAR(255) NOT NULL,
        table_prefix VARCHAR(40) NOT NULL,
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_by UUID)""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_capture_outbox_connection_id ON capture_outbox (connection_id)")
    op.execute("""CREATE TABLE IF NOT EXISTS capture_outbox_tables (
        stream_id UUID NOT NULL,
        table_name VARCHAR(255) NOT NULL,
        connection_id UUID NOT NULL,
        route_value TEXT NOT NULL,
        first_seen TIMESTAMPTZ NOT NULL DEFAULT now(),
        PRIMARY KEY (stream_id, table_name))""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_capture_outbox_tables_connection_id ON capture_outbox_tables (connection_id)")


    op.execute("ALTER TABLE capture_source_settings ADD COLUMN IF NOT EXISTS spill_alert_bytes BIGINT")
    op.execute("ALTER TABLE capture_slots ADD COLUMN IF NOT EXISTS spill_bytes BIGINT")
    op.execute("ALTER TABLE capture_slots ADD COLUMN IF NOT EXISTS spill_alert_id UUID")


def downgrade() -> None:
    op.execute("ALTER TABLE capture_source_settings DROP COLUMN IF EXISTS spill_alert_bytes")
    op.execute("ALTER TABLE capture_slots DROP COLUMN IF EXISTS spill_bytes")
    op.execute("ALTER TABLE capture_slots DROP COLUMN IF EXISTS spill_alert_id")
    op.execute("DROP TABLE IF EXISTS capture_outbox_tables")
    op.execute("DROP TABLE IF EXISTS capture_outbox")
