"""add the capture tables of the second wave

Revision ID: o1a000000007
Revises: o1a000000009
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000007"
down_revision = "o1a000000009"
branch_labels = None
depends_on = None

NOW = "TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"
TABLES = {
    # Only what is in here is applied. streams.selected_columns and column_mapping of older
    # connections were never applied, and must not start to be by an upgrade.
    "capture_columns": f"""(
        stream_id UUID PRIMARY KEY REFERENCES streams (stream_id) ON DELETE CASCADE,
        columns JSONB,
        renames JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        emptied JSONB DEFAULT '[]'::jsonb NOT NULL,
        updated_at {NOW},
        updated_by UUID)""",
    "capture_table_reloads": f"""(
        stream_id UUID PRIMARY KEY REFERENCES streams (stream_id) ON DELETE CASCADE,
        reload_tag UUID NOT NULL,
        key_from JSONB,
        key_to JSONB,
        requested_at {NOW},
        requested_by UUID)""",
    "capture_modes": f"""(
        connection_id UUID PRIMARY KEY REFERENCES connections (connection_id) ON DELETE CASCADE,
        copy_mode VARCHAR(20) DEFAULT 'follow' NOT NULL,
        repeat_minutes INTEGER,
        next_copy_at TIMESTAMP WITH TIME ZONE,
        last_copy_at TIMESTAMP WITH TIME ZONE,
        on_breaking_change VARCHAR(20) DEFAULT 'continue' NOT NULL,
        updated_at {NOW},
        updated_by UUID)""",
    "capture_holds": f"""(
        hold_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        stream_id UUID NOT NULL REFERENCES streams (stream_id) ON DELETE CASCADE,
        connection_id UUID NOT NULL,
        fingerprint VARCHAR(64) NOT NULL,
        changes JSONB DEFAULT '[]'::jsonb NOT NULL,
        status VARCHAR(20) DEFAULT 'waiting' NOT NULL,
        opened_at {NOW},
        decided_at TIMESTAMP WITH TIME ZONE,
        decided_by UUID)""",
    "capture_table_columns": """(
        source_id UUID NOT NULL REFERENCES sources (source_id) ON DELETE CASCADE,
        schema_name VARCHAR(255) NOT NULL,
        table_name VARCHAR(255) NOT NULL,
        column_ids JSONB DEFAULT '{}'::jsonb NOT NULL,
        renames JSONB DEFAULT '[]'::jsonb NOT NULL,
        look_wanted_at TIMESTAMP WITH TIME ZONE,
        PRIMARY KEY (source_id, schema_name, table_name))""",
    "capture_source_settings": f"""(
        source_id UUID PRIMARY KEY REFERENCES sources (source_id) ON DELETE CASCADE,
        page_pause_ms INTEGER DEFAULT 0 NOT NULL,
        slow_page_ms INTEGER,
        slot_limit_bytes BIGINT,
        updated_at {NOW},
        updated_by UUID)""",
    "capture_logs": """(
        source_id UUID PRIMARY KEY REFERENCES sources (source_id) ON DELETE CASCADE,
        read_until TIMESTAMP WITH TIME ZONE NOT NULL,
        measured_at TIMESTAMP WITH TIME ZONE,
        kept_seconds BIGINT,
        note TEXT,
        alert_id UUID)""",
}
INDEXES = [
    "UNIQUE INDEX IF NOT EXISTS uq_capture_holds ON capture_holds (stream_id, fingerprint)",
    "INDEX IF NOT EXISTS ix_capture_holds_connection ON capture_holds (connection_id, status)",
]


def upgrade() -> None:
    for name, body in TABLES.items():
        op.execute(f"CREATE TABLE IF NOT EXISTS {name} {body}")
    for index in INDEXES:
        op.execute(f"CREATE {index}")
    op.execute("ALTER TABLE capture_slots ADD COLUMN IF NOT EXISTS given_up_at TIMESTAMP WITH TIME ZONE")
    op.execute("ALTER TABLE capture_slots ADD COLUMN IF NOT EXISTS given_up_alert_id UUID")


def downgrade() -> None:
    op.execute("ALTER TABLE capture_slots DROP COLUMN IF EXISTS given_up_alert_id, DROP COLUMN IF EXISTS given_up_at")
    for name in reversed(TABLES):
        op.execute(f"DROP TABLE IF EXISTS {name}")
