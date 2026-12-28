"""alerts under one cause, escalation, default rules, and checks per table (freshness, rows, empty values)

Revision ID: o1a000000010
Revises: o1a000000008
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000010"
down_revision = "o1a000000008"
branch_labels = None
depends_on = None

NO_ID = "00000000-0000-0000-0000-000000000000"
OWNER = "bank_id UUID,\n        sub_tenant_id UUID"
TIMES = """created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"""
ID = "UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY"


def upgrade() -> None:
    op.execute("ALTER TABLE alerts ADD COLUMN IF NOT EXISTS cause_alert_id UUID")
    op.execute("CREATE INDEX IF NOT EXISTS ix_alerts_cause_alert_id ON alerts (cause_alert_id) WHERE cause_alert_id IS NOT NULL")

    op.execute("ALTER TABLE alert_rules ADD COLUMN IF NOT EXISTS default_key VARCHAR(50)")
    op.execute("ALTER TABLE alert_rules ADD COLUMN IF NOT EXISTS all_channels BOOLEAN DEFAULT false NOT NULL")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_alert_rules_default ON alert_rules "
               f"(coalesce(bank_id, '{NO_ID}'::uuid), coalesce(sub_tenant_id, '{NO_ID}'::uuid), default_key) WHERE default_key IS NOT NULL")

    op.execute(f"""CREATE TABLE IF NOT EXISTS alert_escalations (
        escalation_id {ID},
        {OWNER},
        escalation_name VARCHAR(255) NOT NULL,
        min_severity VARCHAR(20) NOT NULL,
        after_minutes INTEGER NOT NULL,
        repeat_minutes INTEGER,
        channel_ids JSONB DEFAULT '[]'::jsonb NOT NULL,
        is_active BOOLEAN DEFAULT true NOT NULL,
        active_since TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        created_by UUID,
        updated_by UUID,
        {TIMES}
    )""")
    op.execute("ALTER TABLE alert_notification_logs ADD COLUMN IF NOT EXISTS purpose VARCHAR(20) DEFAULT 'raised' NOT NULL")
    op.execute("ALTER TABLE alert_notification_logs ADD COLUMN IF NOT EXISTS escalation_id UUID")
    op.execute("ALTER TABLE alert_notification_logs ADD COLUMN IF NOT EXISTS round INTEGER DEFAULT 0 NOT NULL")

    op.execute(f"""CREATE TABLE IF NOT EXISTS table_limits (
        table_limit_id {ID},
        {OWNER},
        connection_id UUID NOT NULL,
        source_table VARCHAR(512) DEFAULT '' NOT NULL,
        is_watched BOOLEAN,
        time_column VARCHAR(255),
        behind_minutes INTEGER,
        drop_percent INTEGER,
        empty_points INTEGER,
        updated_by UUID,
        {TIMES}
    )""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_table_limits ON table_limits (connection_id, source_table)")

    op.execute(f"""CREATE TABLE IF NOT EXISTS table_checks (
        table_check_id {ID},
        {OWNER},
        connection_id UUID NOT NULL,
        source_table VARCHAR(512) NOT NULL,
        copy_table VARCHAR(512) NOT NULL,
        time_column VARCHAR(255),
        source_newest TIMESTAMP WITH TIME ZONE,
        copy_newest TIMESTAMP WITH TIME ZONE,
        awaited TIMESTAMP WITH TIME ZONE,
        behind_since TIMESTAMP WITH TIME ZONE,
        fresh_at TIMESTAMP WITH TIME ZONE,
        fresh_problem TEXT,
        row_count BIGINT,
        rows_before BIGINT,
        row_counts JSONB DEFAULT '[]'::jsonb NOT NULL,
        empty_shares JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        emptier JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        content_at TIMESTAMP WITH TIME ZONE,
        content_problem TEXT,
        {TIMES}
    )""")
    op.execute("CREATE UNIQUE INDEX IF NOT EXISTS uq_table_checks ON table_checks (connection_id, source_table)")
    for table in ("alert_escalations", "table_limits", "table_checks"):
        op.execute(f"CREATE INDEX IF NOT EXISTS ix_{table}_bank_id ON {table} (bank_id)")


def downgrade() -> None:
    for table in ("table_checks", "table_limits", "alert_escalations"):
        op.execute(f"DROP TABLE IF EXISTS {table}")
    op.execute("ALTER TABLE alert_notification_logs DROP COLUMN IF EXISTS round, DROP COLUMN IF EXISTS escalation_id, "
               "DROP COLUMN IF EXISTS purpose")
    op.execute("DROP INDEX IF EXISTS uq_alert_rules_default")
    op.execute("ALTER TABLE alert_rules DROP COLUMN IF EXISTS all_channels, DROP COLUMN IF EXISTS default_key")
    op.execute("DROP INDEX IF EXISTS ix_alerts_cause_alert_id")
    op.execute("ALTER TABLE alerts DROP COLUMN IF EXISTS cause_alert_id")
