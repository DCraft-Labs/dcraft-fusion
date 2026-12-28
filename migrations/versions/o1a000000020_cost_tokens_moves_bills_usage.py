"""cost: tokens of language models, queries answered without Trino, data transfer on cloud bills, usage of this product

Revision ID: o1a000000020
Revises: o1a000000019
Create Date: 2026-12-26
"""
from alembic import op

revision = "o1a000000020"
down_revision = "o1a000000019"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"


def upgrade() -> None:
    op.execute("ALTER TABLE cost_spend ALTER COLUMN engine TYPE VARCHAR(100)")  # a wider text needs no rewrite
    op.execute("""CREATE TABLE IF NOT EXISTS cost_tokens (
        cost_token_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        day DATE NOT NULL,
        model VARCHAR(255) NOT NULL,
        caller VARCHAR(255) NOT NULL,
        person VARCHAR(255) NOT NULL DEFAULT '',
        instance VARCHAR(64) NOT NULL,
        calls BIGINT NOT NULL DEFAULT 0,
        input_tokens BIGINT NOT NULL DEFAULT 0,
        cached_tokens BIGINT NOT NULL DEFAULT 0,
        output_tokens BIGINT NOT NULL DEFAULT 0,
        usd DOUBLE PRECISION NOT NULL DEFAULT 0,
        unpriced BIGINT NOT NULL DEFAULT 0)""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_cost_tokens
        ON cost_tokens (coalesce(bank_id, '{NO_BANK}'::uuid), day, model, caller, person, instance)""")

    op.execute("""CREATE TABLE IF NOT EXISTS cost_moves (
        cost_move_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        fingerprint VARCHAR(64) NOT NULL,
        sql_shape TEXT NOT NULL DEFAULT '',
        runs BIGINT NOT NULL DEFAULT 0,
        could_move BIGINT NOT NULL DEFAULT 0,
        moved BIGINT NOT NULL DEFAULT 0,
        fell_back BIGINT NOT NULL DEFAULT 0,
        same BIGINT NOT NULL DEFAULT 0,
        different BIGINT NOT NULL DEFAULT 0,
        unclear BIGINT NOT NULL DEFAULT 0,
        reused BIGINT NOT NULL DEFAULT 0,
        saved_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
        could_save_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
        reason TEXT NOT NULL DEFAULT '',
        difference TEXT NOT NULL DEFAULT '',
        result_columns JSONB,
        trino_ms BIGINT,
        duckdb_ms BIGINT,
        first_same_at TIMESTAMPTZ,
        first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now())""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_cost_moves
        ON cost_moves (coalesce(bank_id, '{NO_BANK}'::uuid), fingerprint)""")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_savings (
        cost_saving_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        day DATE NOT NULL,
        runs BIGINT NOT NULL DEFAULT 0,
        reused BIGINT NOT NULL DEFAULT 0,
        moved BIGINT NOT NULL DEFAULT 0,
        saved_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
        problem TEXT NOT NULL DEFAULT '',
        seen_at TIMESTAMPTZ NOT NULL DEFAULT now())""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_cost_savings
        ON cost_savings (coalesce(bank_id, '{NO_BANK}'::uuid), day)""")

    op.execute("""CREATE TABLE IF NOT EXISTS cost_bills (
        cost_bill_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        name VARCHAR(255) NOT NULL,
        cloud VARCHAR(20) NOT NULL,
        config JSONB NOT NULL,
        tag VARCHAR(63) NOT NULL,
        due_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        read_at TIMESTAMPTZ,
        error TEXT,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now())""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_cost_bills ON cost_bills (coalesce(bank_id, '{NO_BANK}'::uuid), name)""")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_transfers (
        cost_transfer_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        cost_bill_id UUID NOT NULL REFERENCES cost_bills (cost_bill_id) ON DELETE CASCADE,
        bank_id UUID,
        day DATE NOT NULL,
        kind VARCHAR(20) NOT NULL,
        route VARCHAR(255) NOT NULL DEFAULT '',
        service VARCHAR(255) NOT NULL DEFAULT '',
        resource VARCHAR(1024) NOT NULL DEFAULT '',
        tag_value VARCHAR(255) NOT NULL DEFAULT '',
        gb DOUBLE PRECISION,
        amount DOUBLE PRECISION NOT NULL,
        currency VARCHAR(10) NOT NULL)""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_cost_transfers ON cost_transfers (cost_bill_id, day)")

    op.execute("""CREATE TABLE IF NOT EXISTS usage_state (
        usage_state_id SMALLINT PRIMARY KEY DEFAULT 1 CHECK (usage_state_id = 1),
        is_on BOOLEAN NOT NULL DEFAULT false,
        since TIMESTAMPTZ,
        counted_at TIMESTAMPTZ)""")
    op.execute("""CREATE TABLE IF NOT EXISTS usage_rows (
        connection_id UUID NOT NULL,
        day DATE NOT NULL,
        bank_id UUID,
        rows_written BIGINT NOT NULL DEFAULT 0,
        upto TIMESTAMPTZ,
        minutes_missing INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY (connection_id, day))""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_usage_rows ON usage_rows (day, bank_id)")
    op.execute("""CREATE TABLE IF NOT EXISTS usage_days (
        usage_day_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        day DATE NOT NULL,
        connections INTEGER NOT NULL DEFAULT 0,
        connections_not_counted INTEGER NOT NULL DEFAULT 0,
        tables INTEGER NOT NULL DEFAULT 0,
        seats INTEGER NOT NULL DEFAULT 0,
        modules JSONB NOT NULL DEFAULT '[]'::jsonb)""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_usage_days ON usage_days (coalesce(bank_id, '{NO_BANK}'::uuid), day)""")
    op.execute("""CREATE TABLE IF NOT EXISTS usage_reports (
        usage_report_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
        bank_id UUID,
        is_everyone BOOLEAN NOT NULL DEFAULT false,
        month DATE NOT NULL,
        document JSONB NOT NULL,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now())""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_usage_reports
        ON usage_reports (month, is_everyone, coalesce(bank_id, '{NO_BANK}'::uuid))""")


def downgrade() -> None:
    for table in ("usage_reports", "usage_days", "usage_rows", "usage_state", "cost_transfers", "cost_bills", "cost_savings", "cost_moves", "cost_tokens"):
        op.execute(f"DROP TABLE IF EXISTS {table}")
