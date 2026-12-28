"""privacy: copies of the ledger's hash, intake from outside, places out of reach, erasing again, signing key

Revision ID: o1a000000002
Revises: o1a000000001
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000002"
down_revision = "o1a000000001"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"
TIMES = "created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()"

TABLES = {
    # Where the latest hash of a customer's ledger is copied to.
    "evidence_anchors": f"""evidence_anchor_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID,
        bucket VARCHAR(255) NOT NULL, prefix VARCHAR(512) NOT NULL DEFAULT '', region VARCHAR(60), endpoint VARCHAR(512),
        access_key VARCHAR(255), secret_encrypted TEXT, lock_days INTEGER NOT NULL DEFAULT 0,
        every_minutes INTEGER NOT NULL DEFAULT 60, enabled BOOLEAN NOT NULL DEFAULT true,
        written_seq BIGINT NOT NULL DEFAULT 0, written_at TIMESTAMPTZ, tried_at TIMESTAMPTZ, error TEXT, {TIMES}""",
    # Systems outside that may send requests. Only a hash of the token is kept.
    "privacy_intakes": f"""privacy_intake_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID,
        name VARCHAR(255) NOT NULL, token_hash VARCHAR(64) NOT NULL UNIQUE, law VARCHAR(20),
        callback_url VARCHAR(1024), callback_secret_encrypted TEXT, created_by UUID NOT NULL,
        last_used_at TIMESTAMPTZ, revoked_at TIMESTAMPTZ, {TIMES}""",
    # What a request has besides its erasure: law, sender, answers sent back, warnings given.
    "erasure_request_facts": f"""erasure_request_id UUID PRIMARY KEY, bank_id UUID, law VARCHAR(20),
        origin VARCHAR(20) NOT NULL DEFAULT 'console', privacy_intake_id UUID, external_ref VARCHAR(255),
        excluded JSONB NOT NULL DEFAULT '[]'::jsonb, warned_at TIMESTAMPTZ, overdue_at TIMESTAMPTZ,
        told_status VARCHAR(30), tell_after TIMESTAMPTZ, tell_tries INTEGER NOT NULL DEFAULT 0, tell_error TEXT, {TIMES}""",
    # Backups, topics, caches ... that this product cannot reach, and who confirms them.
    "privacy_places": f"""privacy_place_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID,
        name VARCHAR(255) NOT NULL, kind VARCHAR(30) NOT NULL, how TEXT, responsible_id UUID NOT NULL,
        retired_at TIMESTAMPTZ, {TIMES}""",
    "privacy_confirmations": f"""privacy_confirmation_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID,
        erasure_request_id UUID NOT NULL, privacy_place_id UUID NOT NULL, name VARCHAR(255) NOT NULL, kind VARCHAR(30) NOT NULL,
        responsible_id UUID NOT NULL, outcome VARCHAR(20), note TEXT, confirmed_by UUID, confirmed_at TIMESTAMPTZ, {TIMES},
        UNIQUE (erasure_request_id, privacy_place_id)""",
    # Erase everyone again, after a table or a destination was restored from a backup.
    "erase_again_runs": f"""erase_again_run_id UUID PRIMARY KEY DEFAULT uuid_generate_v4(), bank_id UUID,
        reason TEXT NOT NULL, connection_id UUID, table_ref VARCHAR(512), status VARCHAR(20) NOT NULL DEFAULT 'requested',
        plan JSONB NOT NULL DEFAULT '{{}}'::jsonb, requested_by UUID NOT NULL, approved_by UUID, closed_at TIMESTAMPTZ, {TIMES},
        CONSTRAINT ck_erase_again_two_people CHECK (approved_by IS NULL OR approved_by <> requested_by)""",
    # The key this installation signs certificates with. The private half is encrypted.
    "installation_keys": f"""installation_key_id VARCHAR(32) PRIMARY KEY, purpose VARCHAR(30) NOT NULL,
        public_key TEXT NOT NULL, private_encrypted TEXT NOT NULL, retired_at TIMESTAMPTZ, {TIMES}""",
}
INDEXES = [
    f"CREATE UNIQUE INDEX IF NOT EXISTS uq_evidence_anchors ON evidence_anchors (coalesce(bank_id, '{NO_BANK}'::uuid))",
    "CREATE UNIQUE INDEX IF NOT EXISTS uq_installation_keys ON installation_keys (purpose) WHERE retired_at IS NULL",
    "CREATE UNIQUE INDEX IF NOT EXISTS uq_erasure_external ON erasure_request_facts (privacy_intake_id, external_ref) WHERE external_ref IS NOT NULL",
    "CREATE INDEX IF NOT EXISTS ix_privacy_confirmations_place ON privacy_confirmations (privacy_place_id)",
    "CREATE INDEX IF NOT EXISTS ix_erase_again_open ON erase_again_runs (status) WHERE closed_at IS NULL",
]


def upgrade() -> None:
    for name, columns in TABLES.items():
        op.execute(f"CREATE TABLE IF NOT EXISTS {name} ({columns})")
    for index in INDEXES:
        op.execute(index)


def downgrade() -> None:
    for name in reversed(TABLES):
        op.execute(f"DROP TABLE IF EXISTS {name}")
