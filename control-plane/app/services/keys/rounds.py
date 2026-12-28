"""What happens to customer keys by itself: each one is tried every minute, and stored secrets follow a changed key."""
from __future__ import annotations

import logging
import time
from datetime import datetime, timedelta, timezone
from typing import Any, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import KeyReference
from app.services.keys import people, providers, rewrap, store
from app.services.keys.models import CustomerDataKey, KeyReader
from app.services.platform import evidence
from app.services.platform.privacy_alerts import tell

log = logging.getLogger(__name__)

EVERY = timedelta(seconds=60)
WRAP_AGAIN = timedelta(days=1)  # a key service that made a new version of its key gets the data key wrapped with it
ALERT = "customer_key_unavailable"
SYSTEM = "service:keys"


def _now() -> datetime:
    return datetime.now(timezone.utc)


def broken_rule(db: Session, bank_id: Optional[UUID], place: Optional[providers.Place]) -> Optional[str]:
    return next((why for why in (check(db, bank_id, place) for check in store.CHECKS) if why), None)


def record(db: Session, ref: KeyReference, actor: str, action: str, **facts: Any) -> None:
    evidence.append(db, bank_id=ref.bank_id, actor=actor, kind="key_change", subject=str(ref.key_reference_id),
                    body={"action": action, "provider": ref.provider, "name": ref.name, **facts})


STOPPED = "Everything that needs this key has stopped: connections, erasures and reading encrypted columns. Nothing is lost. "
SAYS = {  # severity, title, what it means
    "withdrawn": ("critical", "Your encryption key cannot be used", STOPPED + "It goes on by itself when the key can be used again."),
    "forbidden": ("critical", "Your encryption key is in a place that is not allowed",
                  STOPPED + "Choose another key under Privacy, Encryption keys. What is stored moves to it, and then work goes on."),
    "unreachable": ("high", "Your key service does not answer",
                    "What is running goes on for up to ten minutes. After that everything that needs this key stops until the service answers."),
}


def _set(db: Session, ref: KeyReference, state: str, reason: Optional[str]) -> None:
    if ref.state != state:
        record(db, ref, SYSTEM, "state", state=state, reason=reason)
        if state in SAYS:
            severity, title, meaning = SAYS[state]
            tell(db, bank_id=ref.bank_id, kind=ALERT, severity=severity, title=title, message=f"{ref.name}: {reason}. {meaning}",
                 context={"key_reference_id": str(ref.key_reference_id), "state": state})
    ref.state, ref.reason = state, reason


def check(db: Session, ref: KeyReference) -> str:
    """Use the key once, really: only the key service knows whether it still may be used. Joins the caller's transaction."""
    ref.checked_at, why = _now(), None
    try:
        service = store.service_of(ref)
        why = broken_rule(db, ref.bank_id, service.place())
        used = db.query(CustomerDataKey).filter(CustomerDataKey.key_reference_id == ref.key_reference_id).order_by(
            CustomerDataKey.active.desc(), CustomerDataKey.created_at.desc()).first()
        if used is None:
            try_out(service)
        elif len(service.unwrap(used.wrapped, used.key_version)) != 32:
            raise providers.Withdrawn("The key service gave back something that is not the data key")
        _set(db, ref, "forbidden" if why else "working", why)
        if why is None and used is not None and used.active and used.wrapped_at < _now() - WRAP_AGAIN:
            wrap_again(db, ref, used, service)
    except (providers.Withdrawn, providers.Invalid) as exc:
        _set(db, ref, "withdrawn", str(exc))
    except providers.Unreachable as exc:
        _set(db, ref, "forbidden" if why else "unreachable", why or str(exc))  # no answer must not hide a broken rule
    return ref.state


def try_out(service: Any) -> None:
    canary = b"\x5a" * 32
    wrapped, version = service.wrap(canary)
    if service.unwrap(wrapped, version) != canary:
        raise providers.Withdrawn("The key service did not give back what it was given")


def wrap_again(db: Session, ref: KeyReference, key: CustomerDataKey, service: Any, actor: str = SYSTEM) -> bool:
    """Wrap the data key with the present version of the customer's key. True when that is another version than before."""
    before, raw = key.key_version, service.unwrap(key.wrapped, key.key_version)
    key.wrapped, key.key_version = service.wrap(raw)
    key.wrapped_at = _now()
    if key.key_version != before or actor != SYSTEM:
        record(db, ref, actor, "wrapped_again", new_version=key.key_version != before)
    return key.key_version != before


def follow(db: Session, seconds: float = 6.0) -> int:
    """Move secrets and people's keys to the active data key of their customer, then forget the old data key. Commits."""
    old = db.query(CustomerDataKey).filter(CustomerDataKey.active.is_(False)).order_by(CustomerDataKey.created_at).all()
    with store.leaving(k.data_key_id for k in old):
        left = _move(db, old, seconds)
    _retire(db)
    return left


def _retire(db: Session) -> None:
    """A customer's key that protects nothing any more is not tried again, and its login goes. Its owner may delete it."""
    for ref in db.query(KeyReference).filter(
            KeyReference.purpose == store.PURPOSE, KeyReference.active.is_(True),
            ~db.query(CustomerDataKey).filter(CustomerDataKey.key_reference_id == KeyReference.key_reference_id).exists()).with_for_update(skip_locked=True):
        ref.active, ref.login_encrypted = False, None
        record(db, ref, SYSTEM, "no_longer_needed")
    db.commit()


def _move(db: Session, old: List[CustomerDataKey], seconds: float) -> int:
    until, left = time.monotonic() + seconds, 0
    fresh = [r for (r,) in db.query(CustomerDataKey.data_key_id).filter(CustomerDataKey.active.is_(True), (CustomerDataKey.moved_at.is_(None))
        # Once a day again, for a secret that some code saved past the ORM.
        | CustomerDataKey.key_reference_id.isnot(None) & (CustomerDataKey.moved_at < _now() - WRAP_AGAIN))]
    for ident in fresh:
        key = db.get(CustomerDataKey, ident)
        try:
            to = key.data_key_id if key.key_reference_id else None
            if rewrap.move_all(db, key.bank_id, to, max(until - time.monotonic(), 0.5)):
                db.get(CustomerDataKey, ident).moved_at = _now()
                db.commit()
        except store.KeyUnavailable:
            db.rollback()
    for key in old:
        ident, bank = key.data_key_id, key.bank_id
        try:
            now = store.active(db, bank)
            if now is None or now.moved_at is None:
                left += 1
                continue
            while (n := people.move_some(db, bank, now.data_key_id)) and time.monotonic() < until:
                db.commit()
            db.commit()
            if n == 0:
                db.query(CustomerDataKey).filter(CustomerDataKey.data_key_id == ident).delete()
                db.commit()
            else:
                left += 1
        except store.KeyUnavailable:
            db.rollback()
            left += 1
    return left


def run(db: Session) -> int:
    """Called every few seconds, together with the rest of the privacy module."""
    ids = [i for (i,) in db.query(KeyReference.key_reference_id).filter(
        KeyReference.purpose == store.PURPOSE, KeyReference.active.is_(True),
        (KeyReference.checked_at.is_(None)) | (KeyReference.checked_at < _now() - EVERY)).order_by(KeyReference.checked_at.nullsfirst()).limit(20)]
    for ident in ids:
        ref = db.query(KeyReference).filter(KeyReference.key_reference_id == ident).with_for_update(skip_locked=True).first()
        if ref is not None:
            check(db, ref)
        db.commit()
    follow(db)
    count_uses(db)
    return len(ids)


def count_uses(db: Session) -> None:
    """What readers opened goes into the ledger as one entry per reader and five minutes, not one per query."""
    for reader in db.query(KeyReader).filter(KeyReader.unwritten > 0, KeyReader.used_at < _now() - timedelta(minutes=5)).with_for_update(skip_locked=True):
        evidence.append(db, bank_id=reader.bank_id, actor=f"reader:{reader.key_reader_id}", kind="person_values_opened", subject=reader.name,
                        body={"keys": reader.unwritten, "until": reader.used_at.isoformat()})
        reader.unwritten = 0
    db.commit()
