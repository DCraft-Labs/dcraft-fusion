"""The database functions that add to the evidence ledger. Migration ``o1a000000014`` makes them; a database that is
made from the models gets them here."""
from sqlalchemy import DDL, event

from app.models.platform import Evidence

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

event.listen(Evidence.__table__, "after_create", DDL(LEDGER.replace("%", "%%")).execute_if(dialect="postgresql"))
