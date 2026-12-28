"""add capture_slots (replication slots on the customers' PostgreSQL servers)

Revision ID: l6f7a8b9c0d1
Revises: k5e6f7a8b9c0
Create Date: 2026-12-24
"""
from alembic import op

revision = "l6f7a8b9c0d1"
down_revision = "k5e6f7a8b9c0"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS capture_slots (
        capture_slot_id UUID DEFAULT uuid_generate_v4() NOT NULL,
        source_id UUID NOT NULL,
        slot_name VARCHAR(63) NOT NULL,
        status VARCHAR(20) DEFAULT 'watched' NOT NULL,
        expected BOOLEAN DEFAULT false NOT NULL,
        seen_at TIMESTAMP WITH TIME ZONE,
        measured_at TIMESTAMP WITH TIME ZONE,
        held_bytes BIGINT,
        wal_status VARCHAR(20),
        is_active BOOLEAN,
        drop_requested_at TIMESTAMP WITH TIME ZONE,
        dropped_at TIMESTAMP WITH TIME ZONE,
        attempts INTEGER DEFAULT 0 NOT NULL,
        next_try_at TIMESTAMP WITH TIME ZONE,
        last_error TEXT,
        drop_alert_id UUID,
        log_alert_id UUID,
        bank_id UUID,
        sub_tenant_id UUID,
        created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (capture_slot_id),
        CONSTRAINT uq_capture_slots UNIQUE (source_id, slot_name)
    )""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_capture_slots_due ON capture_slots (next_try_at) WHERE status = 'dropping'")
    op.execute("CREATE INDEX IF NOT EXISTS ix_capture_slots_bank_id ON capture_slots (bank_id)")
    op.execute("CREATE INDEX IF NOT EXISTS ix_capture_slots_sub_tenant_id ON capture_slots (sub_tenant_id)")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS capture_slots")
