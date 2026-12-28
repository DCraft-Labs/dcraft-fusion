"""Columns that stay unreadable but usable: the mask ``token`` replaces each value by a token made with the customer's key.

The writers make the tokens. Here is who may turn them back: people that somebody else has let, each time with a reason
and an entry in the ledger, and with the approval of a second person unless they may do it alone.
A tokenised column is still personal data for the law and for the residency rules, because the tokens can be turned back.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Sequence, Tuple
from uuid import UUID

from sqlalchemy import update
from sqlalchemy.orm import Session

from app.models.auth import User
from app.models.connection import Connection, Stream
from app.models.governance import TokenOpening, TokenReader
from app.models.source_destination import Destination
from app.services.platform import evidence
from app.services.platform.access_tables import mine
from app.services.platform.privacy_tables import steps_of, stream_target

try:
    from app.services import keys as customer_keys
except ImportError:  # an installation without the module for keys
    customer_keys = None

WAITS, OPENS = timedelta(days=7), timedelta(days=1)  # for a decision, and after it
MISSING = "This installation has no module for keys, so there are no tokens"


class Refused(Exception):
    """``code`` is the HTTP status. The text is safe to show."""

    def __init__(self, code: int, text: str):
        super().__init__(text)
        self.code = code


def now() -> datetime:
    return datetime.now(timezone.utc)


def key_for_writer(db: Session, bank_id: Optional[UUID]) -> Tuple[bytes, int]:
    """The key and how many seconds a writer may keep it. Raises KeyUnavailable. Joins the caller's transaction."""
    if customer_keys is None:
        raise Refused(409, MISSING)
    from app.services.keys import people
    return people.fixed_key(db, bank_id, people.TOKENS), people.VALID_FOR


def _fixed(db: Session, bank_id: Optional[UUID]) -> Any:
    if customer_keys is None:
        raise Refused(409, MISSING)
    return customer_keys.tokens(db, bank_id)


def reader(db: Session, bank_id: Optional[UUID], user_id: UUID) -> TokenReader:
    row = mine(db.query(TokenReader), TokenReader, bank_id).filter(TokenReader.user_id == user_id).first()
    if row is None:
        raise Refused(403, "You are not one of the people who may turn tokens back. Somebody who may change rules can add you")
    return row


def _log(db: Session, bank_id: Optional[UUID], who: UUID, kind: str, subject: Any, **body: Any) -> None:
    evidence.append(db, bank_id=bank_id, actor=f"user:{who}", kind=kind, subject=str(subject), body=body)


def let(db: Session, bank_id: Optional[UUID], user_id: UUID, alone: bool, by: UUID) -> None:
    if user_id == by:
        raise Refused(409, "Nobody can let themselves. Ask another person who may change rules")
    if db.query(User).filter(User.user_id == user_id, User.is_active.is_(True),
                             User.bank_id.is_(None) if bank_id is None else User.bank_id == bank_id).first() is None:
        raise Refused(404, "This person was not found")
    row = mine(db.query(TokenReader), TokenReader, bank_id).filter(TokenReader.user_id == user_id).with_for_update().first()
    if row is None:
        row = TokenReader(bank_id=bank_id, user_id=user_id)
        db.add(row)
    row.alone, row.created_by = alone, by
    db.flush()
    _log(db, bank_id, by, "token_reader", user_id, allowed=True, alone=alone)


def end(db: Session, bank_id: Optional[UUID], user_id: UUID, by: UUID) -> None:
    if not mine(db.query(TokenReader), TokenReader, bank_id).filter(TokenReader.user_id == user_id).delete():
        raise Refused(404, "This person could not turn tokens back")
    # What was approved for this person ends too.
    mine(db.query(TokenOpening), TokenOpening, bank_id).filter(TokenOpening.user_id == user_id, TokenOpening.state.in_(("waiting", "approved"))).update(
        {"state": "refused", "tokens": []}, synchronize_session=False)
    _log(db, bank_id, by, "token_reader", user_id, allowed=False)


def _clear(db: Session, bank_id: Optional[UUID], values: Sequence[str]) -> List[Optional[str]]:
    fixed, out = _fixed(db, bank_id), []
    for value in values:
        try:
            out.append(fixed.open(value))
        except ValueError:
            out.append(None)  # damaged, or of another customer
    return out


def ask(db: Session, bank_id: Optional[UUID], user_id: UUID, values: Sequence[str], reason: str) -> Tuple[TokenOpening, Optional[List[Optional[str]]]]:
    """The entry, and the values when this person may do it alone. Joins the caller's transaction."""
    who = reader(db, bank_id, user_id)
    _fixed(db, bank_id)  # without a key it makes no sense to ask somebody
    row = TokenOpening(bank_id=bank_id, created_by=user_id, user_id=user_id, reason=reason, tokens=list(values), count=len(values),
                       state="approved" if who.alone else "waiting", valid_until=now() + (OPENS if who.alone else WAITS))
    db.add(row)
    db.flush()
    if not who.alone:
        _log(db, bank_id, user_id, "tokens_asked", row.token_opening_id, count=row.count)
        return row, None
    return row, open_(db, bank_id, user_id, row.token_opening_id)


def _row(db: Session, bank_id: Optional[UUID], ident: UUID) -> TokenOpening:
    row = mine(db.query(TokenOpening), TokenOpening, bank_id).filter(TokenOpening.token_opening_id == ident).with_for_update().first()
    if row is None:
        raise Refused(404, "Not found")
    return row


def decide(db: Session, bank_id: Optional[UUID], ident: UUID, approve: bool, by: UUID) -> TokenOpening:
    row = _row(db, bank_id, ident)
    if row.user_id == by:
        raise Refused(409, "Another person has to decide")
    if row.state != "waiting" or row.valid_until < now():
        raise Refused(409, "This is not waiting for a decision any more")
    row.state, row.decided_by, row.decided_at = "approved" if approve else "refused", by, now()
    row.valid_until = now() + OPENS
    if not approve:
        row.tokens = []
    _log(db, bank_id, by, "tokens_decided", ident, approved=approve, count=row.count)
    return row


def open_(db: Session, bank_id: Optional[UUID], user_id: UUID, ident: UUID) -> List[Optional[str]]:
    """The values, once, for the person who asked."""
    row = _row(db, bank_id, ident)
    if row.user_id != user_id:
        raise Refused(403, "Only the person who asked can see the values")
    reader(db, bank_id, user_id)
    if row.state != "approved" or row.valid_until < now():
        raise Refused(409, "This was not approved, was shown already, or is too old. Ask again")
    out = _clear(db, bank_id, row.tokens)
    row.state, row.opened_at, row.tokens = "opened", now(), []
    _log(db, bank_id, user_id, "tokens_opened", ident, count=row.count, not_readable=out.count(None), alone=row.decided_by is None)
    return out


def make(db: Session, bank_id: Optional[UUID], user_id: UUID, values: Sequence[str]) -> List[str]:
    """The tokens of values, to look for them in a tokenised column. It is logged, because it tells whether a guess is right."""
    reader(db, bank_id, user_id)
    fixed = _fixed(db, bank_id)
    _log(db, bank_id, user_id, "tokens_made", user_id, count=len(values))
    return [fixed.token(v) for v in values]


def _columns(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    rows = (mine(db.query(Stream, Destination), Connection, bank_id).join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Connection.is_deleted.is_(False), Stream.is_enabled.is_(True)))
    out = set()
    for stream, dest in rows:
        for step in steps_of(stream):
            if step.get("type") == "mask" and step.get("strategy") == "token":
                out.add((stream_target(stream, dest), str(step.get("output_column") or step.get("column") or ""), dest.destination_name))
    return [{"table_ref": t, "column": c, "destination": d} for t, c, d in sorted(out)]


def shown(db: Session, bank_id: Optional[UUID], user_id: UUID, manages: bool) -> Dict[str, Any]:
    """For the screen. Who does not manage sees only their own requests."""
    people = mine(db.query(TokenReader), TokenReader, bank_id).order_by(TokenReader.created_at).all()
    rows = mine(db.query(TokenOpening), TokenOpening, bank_id)
    if not manages:
        rows = rows.filter(TokenOpening.user_id == user_id)
    rows = rows.order_by(TokenOpening.created_at.desc()).limit(200).all()
    ids = {i for p in people for i in (p.user_id, p.created_by)} | {i for r in rows for i in (r.user_id, r.decided_by) if i}
    names = {u.user_id: u.username for u in db.query(User).filter(User.user_id.in_(ids))} if ids else {}

    def name(ident: Optional[UUID]) -> Optional[str]:
        return names.get(ident, "a deleted person") if ident else None

    def state(r: TokenOpening) -> str:
        return "expired" if r.state in ("waiting", "approved") and r.valid_until < now() else r.state
    mine_ = next((p for p in people if p.user_id == user_id), None)
    return {
        "available": customer_keys is not None, "may_open": mine_ is not None, "alone": bool(mine_ and mine_.alone), "columns": _columns(db, bank_id),
        "people": [{"user_id": str(p.user_id), "name": name(p.user_id), "alone": p.alone, "let_by": name(p.created_by)} for p in people] if manages else [],
        "openings": [{"token_opening_id": str(r.token_opening_id), "who": name(r.user_id), "own": r.user_id == user_id, "reason": r.reason, "count": r.count,
                      "state": state(r), "decided_by": name(r.decided_by), "created_at": r.created_at, "opened_at": r.opened_at} for r in rows]}


def forget_old(db: Session, bank_id: Optional[UUID]) -> None:
    """Tokens of requests that ended without being shown are not kept. Commits."""
    db.execute(update(TokenOpening).where(TokenOpening.bank_id.is_not_distinct_from(bank_id), TokenOpening.valid_until < now(), TokenOpening.state.in_(("waiting", "approved")))
               .values(tokens=[], state="expired"))
    db.commit()
