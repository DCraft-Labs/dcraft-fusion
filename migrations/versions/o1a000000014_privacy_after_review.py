"""the "do not load again" list survives changes, every copy ever made is remembered, one more person per release

Revision ID: o1a000000014
Revises: o1a000000011
Create Date: 2026-12-25

suppressed_people: ``person_column`` and ``sources`` say what an entry was made for; ``left_alone`` are tables that
were filled from the same source and not part of the erasure. One customer's entries no longer touch another's.
known_copies: one row for each table in each destination that was ever filled, also after its connection is gone.
evidence: entries are added by functions, so that the tables can belong to another owner (``ledger_owner.sql``).
"""
from alembic import op

revision = "o1a000000014"
down_revision = "o1a000000012"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"

UP = [
    """ALTER TABLE suppressed_people
        ADD COLUMN IF NOT EXISTS person_column VARCHAR(255),
        ADD COLUMN IF NOT EXISTS sources JSONB DEFAULT '[]'::jsonb NOT NULL,
        ADD COLUMN IF NOT EXISTS left_alone JSONB DEFAULT '[]'::jsonb NOT NULL,
        ADD COLUMN IF NOT EXISTS carried_from VARCHAR(512),
        ADD COLUMN IF NOT EXISTS release_requested_by UUID,
        ADD COLUMN IF NOT EXISTS release_requested_at TIMESTAMP WITH TIME ZONE""",
    # The plan of the request says by which column the person was erased.
    """UPDATE suppressed_people s SET person_column = found.person_key FROM (
        SELECT DISTINCT ON (r.erasure_request_id, t.value ->> 'table_ref') r.erasure_request_id, t.value ->> 'table_ref' AS table_ref,
               t.value ->> 'person_key' AS person_key
        FROM erasure_requests r, jsonb_each(CASE jsonb_typeof(r.plan -> 'tables') WHEN 'object' THEN r.plan -> 'tables' ELSE '{}'::jsonb END) t
        ORDER BY 1, 2) found
       WHERE s.person_column IS NULL AND s.erasure_request_id = found.erasure_request_id AND s.table_ref = found.table_ref""",
    "ALTER TABLE suppressed_people DROP CONSTRAINT IF EXISTS uq_suppressed_people",
    f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_suppressed_people_of_a_bank ON suppressed_people
        (coalesce(bank_id, '{NO_BANK}'::uuid), connection_id, table_ref, person_hash)""",
    f"""CREATE TABLE IF NOT EXISTS known_copies (
        known_copy_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        bank_id UUID,
        destination_id UUID NOT NULL,
        table_ref VARCHAR(512) NOT NULL,
        connection_id UUID NOT NULL,
        facts JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        seen_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        gone_by UUID,
        gone_at TIMESTAMP WITH TIME ZONE,
        gone_note TEXT,
        CONSTRAINT uq_known_copies UNIQUE (destination_id, table_ref)
    )""",
    "CREATE INDEX IF NOT EXISTS ix_known_copies_bank ON known_copies (bank_id)",
]

DOWN = [
    "DROP TRIGGER IF EXISTS evidence_heads_no_change ON evidence_heads",
    "DROP TRIGGER IF EXISTS evidence_heads_no_truncate ON evidence_heads",
    "DROP FUNCTION IF EXISTS evidence_head_moves_on(), evidence_last(uuid), evidence_add(uuid, bigint, timestamptz, varchar, varchar, varchar, text, varchar, varchar)",
    "DROP TABLE IF EXISTS known_copies",
    "DROP INDEX IF EXISTS uq_suppressed_people_of_a_bank",
    # The old rule knew no customers: of entries that only differ in the customer, one that still applies stays.
    """DELETE FROM suppressed_people s USING suppressed_people o
        WHERE s.connection_id = o.connection_id AND s.table_ref = o.table_ref AND s.person_hash = o.person_hash
          AND (s.released_at IS NOT NULL, s.suppressed_person_id) > (o.released_at IS NOT NULL, o.suppressed_person_id)""",
    "ALTER TABLE suppressed_people DROP CONSTRAINT IF EXISTS uq_suppressed_people",
    "ALTER TABLE suppressed_people ADD CONSTRAINT uq_suppressed_people UNIQUE (connection_id, table_ref, person_hash)",
    """ALTER TABLE suppressed_people DROP COLUMN IF EXISTS person_column, DROP COLUMN IF EXISTS sources, DROP COLUMN IF EXISTS left_alone,
        DROP COLUMN IF EXISTS carried_from, DROP COLUMN IF EXISTS release_requested_by, DROP COLUMN IF EXISTS release_requested_at""",
]


# The same text is in ``app/services/platform/evidence_sql.py``, for databases that are made from the models.
LEDGER = """-- One login may only add entries at the end and read them. The tables can then belong to another owner
-- (migrations/ledger_owner.sql); the functions run with the rights of that owner.
CREATE OR REPLACE FUNCTION evidence_last(of_chain uuid, OUT last_seq bigint, OUT last_hash varchar) AS $$
BEGIN
    INSERT INTO evidence_heads (chain_id, seq, hash) VALUES (of_chain, 0, repeat('0', 64)) ON CONFLICT (chain_id) DO NOTHING;
    -- The row lock is held until the caller commits: writers of one chain take turns.
    SELECT h.seq, h.hash INTO last_seq, last_hash FROM evidence_heads h WHERE h.chain_id = of_chain FOR UPDATE;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp;

CREATE OR REPLACE FUNCTION evidence_add(of_chain uuid, new_seq bigint, new_at timestamptz, new_actor varchar, new_kind varchar,
                                        new_subject varchar, new_body text, new_prev varchar, new_hash varchar) RETURNS void AS $$
BEGIN
    PERFORM 1 FROM evidence_heads h WHERE h.chain_id = of_chain AND h.seq = new_seq - 1 AND h.hash = new_prev FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'evidence is append-only: this entry does not follow the last one';
    END IF;
    INSERT INTO evidence (chain_id, seq, at, actor, kind, subject, body, prev_hash, hash)
        VALUES (of_chain, new_seq, new_at, new_actor, new_kind, new_subject, new_body, new_prev, new_hash);
    UPDATE evidence_heads SET seq = new_seq, hash = new_hash WHERE chain_id = of_chain;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp;
"""

HEAD_GUARD = """-- The head only ever moves on by one.
CREATE OR REPLACE FUNCTION evidence_head_moves_on() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.chain_id = OLD.chain_id AND NEW.seq = OLD.seq + 1 THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'evidence is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS evidence_heads_no_change ON evidence_heads;
CREATE TRIGGER evidence_heads_no_change BEFORE UPDATE OR DELETE ON evidence_heads
    FOR EACH ROW EXECUTE FUNCTION evidence_head_moves_on();
DROP TRIGGER IF EXISTS evidence_heads_no_truncate ON evidence_heads;
CREATE TRIGGER evidence_heads_no_truncate BEFORE TRUNCATE ON evidence_heads
    FOR EACH STATEMENT EXECUTE FUNCTION evidence_head_moves_on();
"""


def upgrade() -> None:
    for statement in (*UP, LEDGER, HEAD_GUARD):
        op.execute(statement)


def downgrade() -> None:
    for statement in DOWN:
        op.execute(statement)
