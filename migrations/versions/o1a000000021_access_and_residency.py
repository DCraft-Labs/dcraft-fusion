"""tools that were seen, transfer assessments, turning tokens back

Revision ID: o1a000000021
Revises: o1a000000020
Create Date: 2026-12-26
"""
from alembic import op

revision = "o1a000000021"
down_revision = "o1a000000020"
branch_labels = None
depends_on = None

BANK = "coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid)"
OWNER = "bank_id UUID, sub_tenant_id UUID, created_by UUID"
STAMPS = "created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()"


def upgrade() -> None:
    op.execute(f"""CREATE TABLE IF NOT EXISTS tool_pins (
        tool_pin_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        {OWNER},
        tool VARCHAR(1000) NOT NULL,
        state VARCHAR(20) NOT NULL,
        approved_hash VARCHAR(64),
        approved_text TEXT,
        seen_hash VARCHAR(64),
        seen_text TEXT,
        seen_at TIMESTAMPTZ,
        found JSONB NOT NULL DEFAULT '{{}}'::jsonb,
        decided_by VARCHAR(255),
        decided_at TIMESTAMPTZ,
        {STAMPS})""")
    op.execute(f"CREATE UNIQUE INDEX IF NOT EXISTS uq_tool_pins ON tool_pins ({BANK}, tool)")
    op.execute(f"""CREATE TABLE IF NOT EXISTS token_readers (
        token_reader_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        {OWNER},
        user_id UUID NOT NULL,
        alone BOOLEAN NOT NULL DEFAULT false,
        {STAMPS},
        CONSTRAINT ck_token_readers_two_people CHECK (created_by IS NOT NULL AND created_by <> user_id))""")
    op.execute(f"CREATE UNIQUE INDEX IF NOT EXISTS uq_token_readers ON token_readers ({BANK}, user_id)")
    op.execute(f"""CREATE TABLE IF NOT EXISTS token_openings (
        token_opening_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        {OWNER},
        user_id UUID NOT NULL,
        reason VARCHAR(1000) NOT NULL,
        tokens JSONB NOT NULL DEFAULT '[]'::jsonb,
        count INTEGER NOT NULL,
        state VARCHAR(20) NOT NULL,
        decided_by UUID,
        decided_at TIMESTAMPTZ,
        valid_until TIMESTAMPTZ NOT NULL,
        opened_at TIMESTAMPTZ,
        {STAMPS},
        CONSTRAINT ck_token_openings_two_people CHECK (decided_by IS NULL OR decided_by <> user_id))""")
    op.execute(f"CREATE INDEX IF NOT EXISTS ix_token_openings ON token_openings ({BANK}, created_at)")
    op.execute(f"""CREATE TABLE IF NOT EXISTS transfer_assessments (
        transfer_assessment_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        {OWNER},
        connection_id UUID NOT NULL,
        place VARCHAR(300) NOT NULL,
        state VARCHAR(20) NOT NULL,
        answers JSONB NOT NULL DEFAULT '{{}}'::jsonb,
        facts JSONB NOT NULL DEFAULT '{{}}'::jsonb,
        fingerprint VARCHAR(64),
        writers JSONB NOT NULL DEFAULT '[]'::jsonb,
        written_by UUID NOT NULL,
        asked_at TIMESTAMPTZ,
        approved_by UUID,
        approved_at TIMESTAMPTZ,
        remark VARCHAR(2000),
        review_on DATE NOT NULL,
        {STAMPS},
        CONSTRAINT ck_transfer_assessments_two_people CHECK (approved_by IS NULL OR approved_by <> written_by))""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_transfer_assessments_open ON transfer_assessments (connection_id, place) "
               "WHERE state IN ('draft', 'asked')")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_transfer_assessments_approved ON transfer_assessments (connection_id, place) "
               "WHERE state = 'approved'")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS transfer_assessments")
    op.execute("DROP TABLE IF EXISTS token_openings")
    op.execute("DROP TABLE IF EXISTS token_readers")
    op.execute("DROP TABLE IF EXISTS tool_pins")
