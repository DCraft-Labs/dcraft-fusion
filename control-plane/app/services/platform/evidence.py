"""The evidence ledger: append-only entries, each linked to the one before by hash.

``append`` joins the caller's transaction and never commits, so an entry exists exactly
when the change it describes does. Entries must never contain personal data.
"""
from __future__ import annotations

import hashlib
import json
from datetime import datetime, timezone
from typing import Any, Dict, Optional, Tuple
from uuid import UUID

from sqlalchemy import text
from sqlalchemy.orm import Session

from app.models.platform import NO_BANK, Evidence, EvidenceHead
from app.services.platform import evidence_sql  # noqa: F401  (the functions that ``append`` calls)

GENESIS = "0" * 64


def canonical(value: Any) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)


def chain_of(bank_id: Optional[UUID]) -> UUID:
    return bank_id or UUID(NO_BANK)


def stamp(at: datetime) -> str:
    """The time as it is hashed and exported."""
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def entry_hash(chain_id: UUID, seq: int, at: datetime, actor: str, kind: str, subject: str,
               body: str, prev_hash: str) -> str:
    line = canonical([str(chain_id), seq, stamp(at), actor, kind, subject, body, prev_hash])
    return hashlib.sha256(line.encode("utf-8")).hexdigest()


def append(db: Session, *, bank_id: Optional[UUID], actor: str, kind: str, subject: str,
           body: Optional[Dict[str, Any]] = None) -> Evidence:
    chain_id = chain_of(bank_id)
    db.flush()
    last_seq, last_hash = db.execute(text("SELECT last_seq, last_hash FROM evidence_last(:chain)"), {"chain": chain_id}).one()
    at = datetime.now(timezone.utc)
    seq, written = last_seq + 1, canonical(body or {})
    # The database adds it only when it follows the last entry. The application's login may do nothing else here.
    db.execute(text("SELECT evidence_add(:chain, :seq, :at, :actor, :kind, :subject, :body, :prev, :hash)"), {
        "chain": chain_id, "seq": seq, "at": at, "actor": actor, "kind": kind, "subject": subject, "body": written, "prev": last_hash,
        "hash": entry_hash(chain_id, seq, at, actor, kind, subject, written, last_hash)})
    return db.query(Evidence).filter(Evidence.chain_id == chain_id, Evidence.seq == seq).one()


def verify(db: Session, bank_id: Optional[UUID], after: Tuple[int, str] = (0, GENESIS)) -> Dict[str, Any]:
    """Recompute the chain, whole or after an entry that is known to be right. Also catches entries missing from the end."""
    chain_id = chain_of(bank_id)
    head = db.query(EvidenceHead).filter(EvidenceHead.chain_id == chain_id).populate_existing().first()
    # Entries added while we read are ignored: the check covers the chain up to this head.
    last_seq, last_hash = (head.seq, head.hash) if head else (0, GENESIS)
    count, prev = after
    rows = (db.query(Evidence).filter(Evidence.chain_id == chain_id, Evidence.seq > count, Evidence.seq <= last_seq)
            .order_by(Evidence.seq).yield_per(1000))
    for row in rows:
        expected = entry_hash(chain_id, row.seq, row.at, row.actor, row.kind, row.subject, row.body, prev)
        if row.seq != count + 1 or row.prev_hash != prev or row.hash != expected:
            return {"ok": False, "entries": count, "first_bad_seq": count + 1}
        prev, count = row.hash, count + 1
    if count != last_seq or prev != last_hash:
        return {"ok": False, "entries": count, "first_bad_seq": count + 1}
    return {"ok": True, "entries": count, "first_bad_seq": None}


def separate_owner(db: Session) -> bool:
    """Whether the database keeps this login from changing the ledger. ``migrations/ledger_owner.sql`` sets it up."""
    return bool(db.execute(text("""
        SELECT NOT me.rolsuper AND count(*) = 2 AND bool_and(NOT pg_has_role(me.rolname, c.relowner, 'MEMBER')
               AND NOT has_table_privilege(me.rolname, c.oid, 'INSERT, UPDATE, DELETE, TRUNCATE, TRIGGER'))
        FROM pg_roles me, pg_class c
        WHERE me.rolname = current_user AND c.oid IN (to_regclass('evidence'), to_regclass('evidence_heads'))
        GROUP BY me.rolsuper""")).scalar())
