"""add proof_schedules and proof_runs (comparisons of copies with their source)

Revision ID: o1a000000008
Revises: o1a000000007
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000008"
down_revision = "o1a000000007"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS proof_schedules (
        proof_schedule_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        bank_id UUID,
        connection_id UUID NOT NULL REFERENCES connections (connection_id) ON DELETE CASCADE,
        table_ref VARCHAR(512) NOT NULL,
        options JSONB DEFAULT '{}'::jsonb NOT NULL,
        every_hours INTEGER NOT NULL,
        next_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        enabled BOOLEAN DEFAULT true NOT NULL,
        created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        CONSTRAINT ck_proof_schedules_every CHECK (every_hours BETWEEN 1 AND 8760)
    )""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_proof_schedules_next ON proof_schedules (next_at) WHERE enabled")
    # The job of a run is deleted some day; its counts stay here.
    op.execute("""CREATE TABLE IF NOT EXISTS proof_runs (
        proof_run_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        bank_id UUID,
        proof_schedule_id UUID REFERENCES proof_schedules (proof_schedule_id) ON DELETE SET NULL,
        job_id UUID,
        connection_id UUID,
        destination_id UUID,
        table_ref VARCHAR(512) NOT NULL,
        options JSONB DEFAULT '{}'::jsonb NOT NULL,
        verdict VARCHAR(20),
        reason TEXT,
        counts JSONB DEFAULT '{}'::jsonb NOT NULL,
        started_by UUID,
        started_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        finished_at TIMESTAMP WITH TIME ZONE
    )""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_proof_runs_job ON proof_runs (job_id)")
    op.execute("CREATE INDEX IF NOT EXISTS ix_proof_runs_open ON proof_runs (started_at) WHERE verdict IS NULL")
    op.execute("CREATE INDEX IF NOT EXISTS ix_proof_runs_table ON proof_runs (table_ref, connection_id, started_at DESC)")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS proof_runs")
    op.execute("DROP TABLE IF EXISTS proof_schedules")
