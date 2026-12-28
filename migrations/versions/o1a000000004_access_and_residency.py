"""add data_places, transfer_notes, personal_scans and access_log

Revision ID: o1a000000004
Revises: o1a000000003
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000004"
down_revision = "o1a000000003"
branch_labels = None
depends_on = None

NO_BANK = "coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid)"
WHOSE = """bank_id UUID, sub_tenant_id UUID, created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"""
TABLES = {
    "data_places": f"""(
        data_place_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        place VARCHAR(300) NOT NULL,
        region VARCHAR(60),
        found_region VARCHAR(60),
        found_from VARCHAR(200),
        found_at TIMESTAMP WITH TIME ZONE,
        {WHOSE})""",
    "transfer_notes": f"""(
        transfer_note_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        connection_id UUID NOT NULL,
        place VARCHAR(300) NOT NULL,
        purpose TEXT,
        legal_basis VARCHAR(200),
        safeguard VARCHAR(200),
        recipient VARCHAR(300),
        updated_by VARCHAR(255) NOT NULL,
        {WHOSE})""",
    "personal_scans": f"""(
        personal_scan_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        table_ref VARCHAR(512) NOT NULL,
        destination_id UUID,
        scanned_at TIMESTAMP WITH TIME ZONE NOT NULL,
        columns JSONB DEFAULT '[]'::jsonb NOT NULL,
        rows_read BIGINT DEFAULT 0 NOT NULL,
        complete BOOLEAN DEFAULT false NOT NULL,
        {WHOSE})""",
    "access_log": """(
        access_log_id BIGSERIAL PRIMARY KEY,
        event_id UUID NOT NULL,
        at TIMESTAMP WITH TIME ZONE NOT NULL,
        subject VARCHAR(255) NOT NULL,
        on_behalf_of VARCHAR(255),
        action VARCHAR(20) NOT NULL,
        engine VARCHAR(255) DEFAULT '' NOT NULL,
        target VARCHAR(512) DEFAULT '' NOT NULL,
        tables JSONB DEFAULT '[]'::jsonb NOT NULL,
        decision VARCHAR(20) NOT NULL,
        reason VARCHAR(1000),
        policy VARCHAR(80),
        hidden INTEGER DEFAULT 0 NOT NULL,
        bank_id UUID, sub_tenant_id UUID, created_by UUID)""",
}
INDEXES = [
    f"UNIQUE INDEX IF NOT EXISTS uq_data_places ON data_places ({NO_BANK}, place)",
    "UNIQUE INDEX IF NOT EXISTS uq_transfer_notes ON transfer_notes (connection_id, place)",
    f"UNIQUE INDEX IF NOT EXISTS uq_personal_scans ON personal_scans ({NO_BANK}, table_ref)",
    "UNIQUE INDEX IF NOT EXISTS uq_access_log_event ON access_log (event_id)",
    f"INDEX IF NOT EXISTS ix_access_log_at ON access_log ({NO_BANK}, at)",
    "INDEX IF NOT EXISTS ix_access_log_subject ON access_log (subject, at)",
]


def upgrade() -> None:
    for name, body in TABLES.items():
        op.execute(f"CREATE TABLE IF NOT EXISTS {name} {body}")
    for index in INDEXES:
        op.execute(f"CREATE {index}")


def downgrade() -> None:
    for name in reversed(TABLES):
        op.execute(f"DROP TABLE IF EXISTS {name}")
