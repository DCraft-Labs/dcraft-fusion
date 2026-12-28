"""keys that customers hold, one key per person, and erasing in systems outside

Revision ID: o1a000000019
Revises: o1a000000018
Create Date: 2026-12-26

Only adds. Nothing uses the new tables before a customer chooses a key or a table gets encrypted columns.
"""
from alembic import op

revision = "o1a000000019"
down_revision = "o1a000000018"
branch_labels = None
depends_on = None

MORE = {
    "privacy_places": ("way VARCHAR(20) NOT NULL DEFAULT 'ask'", "setup JSONB NOT NULL DEFAULT '{}'", "login_encrypted TEXT", "state VARCHAR(20)", "reason TEXT",
                       "checked_at TIMESTAMPTZ"),
    "privacy_confirmations": ("way VARCHAR(20) NOT NULL DEFAULT 'ask'", "state VARCHAR(20) NOT NULL DEFAULT 'open'", "facts JSONB NOT NULL DEFAULT '{}'", "error TEXT",
                              "due_at TIMESTAMPTZ", "next_at TIMESTAMPTZ", "approved_by UUID", "approved_at TIMESTAMPTZ"),
    "erasure_request_facts": ("person_for_places TEXT",),
}
BANK = "coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid)"
KEY_COLUMNS = ("name VARCHAR(255) NOT NULL DEFAULT ''", "region VARCHAR(60)", "login_encrypted TEXT", "state VARCHAR(20) NOT NULL DEFAULT 'working'",
               "reason TEXT", "checked_at TIMESTAMPTZ")
TABLES = {
    "customer_data_keys": """data_key_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID, key_reference_id UUID, wrapped TEXT NOT NULL,
        key_version VARCHAR(1024), active BOOLEAN NOT NULL DEFAULT true, created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        wrapped_at TIMESTAMPTZ NOT NULL DEFAULT now(), moved_at TIMESTAMPTZ""",
    "person_keys": """key_id UUID PRIMARY KEY, bank_id UUID, person_hash VARCHAR(64) NOT NULL, data_key_id UUID NOT NULL, sealed BYTEA,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now(), destroyed_at TIMESTAMPTZ, erasure_request_id UUID""",
    "key_readers": """key_reader_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID, name VARCHAR(255) NOT NULL,
        token_hash VARCHAR(64) NOT NULL UNIQUE, created_by UUID NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), approved_by UUID,
        approved_at TIMESTAMPTZ, ended_at TIMESTAMPTZ, used_at TIMESTAMPTZ, unwritten BIGINT NOT NULL DEFAULT 0""",
}
INDEXES = (
    f"UNIQUE INDEX IF NOT EXISTS uq_customer_data_keys ON customer_data_keys ({BANK}) WHERE active",
    f"UNIQUE INDEX IF NOT EXISTS uq_person_keys ON person_keys ({BANK}, person_hash) WHERE destroyed_at IS NULL",
    "INDEX IF NOT EXISTS ix_person_keys_request ON person_keys (erasure_request_id) WHERE erasure_request_id IS NOT NULL",
    "INDEX IF NOT EXISTS ix_person_keys_data_key_id ON person_keys (data_key_id)",
    "INDEX IF NOT EXISTS ix_key_readers_bank_id ON key_readers (bank_id)",
)


def upgrade() -> None:
    for column in KEY_COLUMNS:
        op.execute(f"ALTER TABLE key_references ADD COLUMN IF NOT EXISTS {column}")
    for table, columns in MORE.items():
        for column in columns:
            op.execute(f"ALTER TABLE {table} ADD COLUMN IF NOT EXISTS {column}")
    op.execute("ALTER TABLE table_rules ADD COLUMN IF NOT EXISTS sealed JSONB NOT NULL DEFAULT '{}'")
    for name, columns in TABLES.items():
        op.execute(f"CREATE TABLE IF NOT EXISTS {name} ({columns})")
    for index in INDEXES:
        op.execute(f"CREATE {index}")


def downgrade() -> None:
    for name in reversed(TABLES):
        op.execute(f"DROP TABLE IF EXISTS {name}")
    for table, columns in MORE.items():
        for column in columns:
            op.execute(f"ALTER TABLE {table} DROP COLUMN IF EXISTS {column.split()[0]}")
    op.execute("ALTER TABLE table_rules DROP COLUMN IF EXISTS sealed")
    for column in KEY_COLUMNS:
        op.execute(f"ALTER TABLE key_references DROP COLUMN IF EXISTS {column.split()[0]}")
