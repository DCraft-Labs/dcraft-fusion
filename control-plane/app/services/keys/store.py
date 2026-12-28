"""The data key of each customer: opened by the customer's key service, kept in memory for a short time.

A secret of a customer with an own key is stored as ``ck1.<data key ID>.<encrypted text>``; see ``app/utils/crypto.py``.
When the key service says no, the opened key is forgotten at the next check, and everything that needs it stops with
the reason. When it does not answer, the opened key is used for at most ``KEEP``.
"""
from __future__ import annotations

import json
import logging
import os
import re
import threading
import time
from contextlib import contextmanager
from contextvars import ContextVar
from typing import Any, Callable, Dict, FrozenSet, Iterable, Iterator, List, NamedTuple, Optional, Set, Tuple
from uuid import UUID

from cryptography.exceptions import InvalidTag
from cryptography.fernet import InvalidToken
from sqlalchemy.orm import Session

from app.models.platform import NO_BANK, KeyReference
from app.services.keys import providers
from app.services.keys.models import CustomerDataKey
from app.services.keys.sealed import box, decode, encode, unbox
from app.utils import crypto

log = logging.getLogger(__name__)

PURPOSE = "customer_data"
KEEP, LOOK, REST = 600.0, 5.0, 10.0  # seconds: an opened key, what the database says about its reference, and after a failed question
PREFIX = "ck1."
TOKEN = re.compile(r"ck1\.([0-9a-f]{32})\.([A-Za-z0-9_-]{38,})")

# Rules of other modules on where a key may be: (db, bank_id, place) -> why not, or None. A place of None is ENCRYPTION_KEY of the installation.
CHECKS: List[Callable[[Session, Optional[UUID], Optional[providers.Place]], Optional[str]]] = []


class KeyUnavailable(Exception):
    """The customer's key cannot be used now. The text is safe to show."""


class _Known(NamedTuple):
    at: float
    bank_id: Optional[UUID]
    wrapped: str
    version: Optional[str]
    reference: Optional[Dict[str, Any]]  # None: protected by ENCRYPTION_KEY
    state: str
    reason: Optional[str]


_lock = threading.Lock()
_opened: Dict[UUID, Tuple[float, bytes]] = {}
_known: Dict[UUID, _Known] = {}
_failed: Dict[UUID, Tuple[float, str]] = {}
_active: Dict[Optional[UUID], Tuple[float, Optional[UUID], bool]] = {}  # of a customer: data key, and whether it is their own
_leaving: ContextVar[FrozenSet[UUID]] = ContextVar("keys_leaving", default=frozenset())
_session: ContextVar[Optional[Session]] = ContextVar("keys_session", default=None)


def forget() -> None:
    with _lock:
        _opened.clear()
        _known.clear()
        _failed.clear()
        _active.clear()


@contextmanager
def using(db: Session) -> Iterator[None]:
    """Inside, the data keys are read with this session, so also those that are not committed yet."""
    token = _session.set(db)
    try:
        yield
    finally:
        _session.reset(token)


@contextmanager
def leaving(data_key_ids: Iterable[UUID]) -> Iterator[None]:
    """Inside, these old data keys can be opened although a rule now forbids the customer's key: what they protect is on its way to another."""
    token = _leaving.set(frozenset(data_key_ids))
    try:
        yield
    finally:
        _leaving.reset(token)


@contextmanager
def _db() -> Iterator[Session]:
    db = _session.get()
    if db is not None:
        yield db
        return
    from app.database import SessionLocal
    with SessionLocal() as db:
        yield db


def login_of(ref: KeyReference) -> Dict[str, str]:
    """The login at the key service. It cannot be protected by the key it opens, so ENCRYPTION_KEY protects it."""
    return json.loads(crypto.decrypt_secret(ref.login_encrypted)) if ref.login_encrypted else {}


def service_of(ref: KeyReference) -> Any:
    try:
        login = login_of(ref)
    except InvalidToken:
        raise providers.Invalid("The login at the key service cannot be decrypted. Enter it again") from None
    return providers.provider(ref.provider, ref.address, ref.region, login, str(ref.bank_id or NO_BANK))


def _look(data_key_id: UUID) -> _Known:
    found = _known.get(data_key_id)
    if found and time.monotonic() - found.at < LOOK:
        return found
    with _db() as db, db.no_autoflush:
        row = db.query(CustomerDataKey, KeyReference).outerjoin(
            KeyReference, KeyReference.key_reference_id == CustomerDataKey.key_reference_id).filter(CustomerDataKey.data_key_id == data_key_id).first()
        if row is None:
            raise KeyUnavailable("The data key of this value does not exist any more")
        key, ref = row
        about = None
        if key.key_reference_id is not None:
            if ref is None:
                raise KeyUnavailable("The entry of the customer's key is missing")
            about = {"provider": ref.provider, "address": ref.address, "region": ref.region, "login": ref.login_encrypted, "bank": str(ref.bank_id or NO_BANK)}
        found = _Known(time.monotonic(), key.bank_id, key.wrapped, key.key_version, about, ref.state if ref else "working", ref.reason if ref else None)
    _known[data_key_id] = found
    return found


def data_key(data_key_id: UUID) -> bytes:
    """The opened data key. Raises KeyUnavailable."""
    known = _look(data_key_id)
    if known.state == "withdrawn" or known.state == "forbidden" and data_key_id not in _leaving.get():
        with _lock:
            _opened.pop(data_key_id, None)
        raise KeyUnavailable(f"The customer's key cannot be used: {known.reason or 'it was withdrawn'}")
    held = _opened.get(data_key_id)
    if held and time.monotonic() < held[0]:
        return held[1]
    failed = _failed.get(data_key_id)
    if failed and time.monotonic() < failed[0]:
        raise KeyUnavailable(failed[1])
    try:
        raw = _unwrap(known)
    except KeyUnavailable as exc:
        _failed[data_key_id] = (time.monotonic() + REST, str(exc))
        raise
    with _lock:
        _opened[data_key_id] = (time.monotonic() + KEEP, raw)
    return raw


def _unwrap(known: _Known) -> bytes:
    try:
        if known.reference is None:
            return decode(crypto.platform_decrypt(known.wrapped))
        r = known.reference
        login = json.loads(crypto.platform_decrypt(r["login"])) if r["login"] else {}
        raw = providers.provider(r["provider"], r["address"], r["region"], login, r["bank"]).unwrap(known.wrapped, known.version)
    except InvalidToken:
        raise KeyUnavailable("A key cannot be decrypted. Was ENCRYPTION_KEY changed?") from None
    except providers.KeyProblem as exc:
        raise KeyUnavailable(f"The customer's key cannot be used: {exc}") from None
    if len(raw) != 32:
        raise KeyUnavailable("The key service gave back something that is not the data key")
    return raw


def _about(data_key_id: UUID) -> bytes:
    return b"dcraft customer secret 1 " + data_key_id.bytes


def seal_with(data_key_id: UUID, text: str) -> str:
    return f"{PREFIX}{data_key_id.hex}.{encode(box(data_key(data_key_id), _about(data_key_id), text.encode()))}"


def open_secret(text: str) -> str:
    """The clear text of a ``ck1.`` value. Raises KeyUnavailable, or InvalidToken when the value itself is damaged."""
    found = TOKEN.fullmatch(text)
    if not found:
        raise InvalidToken
    ident = UUID(found[1])
    try:
        return unbox(data_key(ident), _about(ident), decode(found[2])).decode()
    except InvalidTag:
        raise InvalidToken from None


def active(db: Session, bank_id: Optional[UUID]) -> Optional[CustomerDataKey]:
    query = db.query(CustomerDataKey).filter(CustomerDataKey.active.is_(True))
    return query.filter(CustomerDataKey.bank_id.is_(None) if bank_id is None else CustomerDataKey.bank_id == bank_id).first()


def new_key(db: Session, bank_id: Optional[UUID], ref: Optional[KeyReference]) -> CustomerDataKey:
    """Make a data key, protected by the customer's key, or by ENCRYPTION_KEY without one. It becomes the active one."""
    raw = os.urandom(32)
    wrapped, version = service_of(ref).wrap(raw) if ref else (crypto.encrypt_secret(encode(raw)), None)
    before = active(db, bank_id)
    if before is not None:
        before.active = False
        db.flush()
    row = CustomerDataKey(bank_id=bank_id, key_reference_id=ref.key_reference_id if ref else None, wrapped=wrapped, key_version=version, active=True)
    db.add(row)
    db.flush()
    _active.pop(bank_id, None)
    return row


def own_key(db: Session, bank_id: Optional[UUID]) -> Optional[UUID]:
    """The data key for new secrets of a customer who holds their own key; None for everybody else."""
    found = _active.get(bank_id)
    if found is None or time.monotonic() - found[0] > LOOK:
        with db.no_autoflush:
            row = active(db, bank_id)
        found = _active[bank_id] = (time.monotonic(), row.data_key_id if row else None, bool(row and row.key_reference_id))
    return found[1] if found[2] else None


def usable(db: Session, rows: Iterable[Any]) -> List[Any]:
    """The rows whose customer's key can be used. One customer who withdrew theirs must not stop the others."""
    out: List[Any] = []
    refused: Set[Optional[UUID]] = set()
    for row in rows:
        try:
            if row.bank_id not in refused:
                require(db, row.bank_id)
                out.append(row)
        except KeyUnavailable as exc:
            refused.add(row.bank_id)
            log.warning("Nothing of customer %s is given to the workers. %s", row.bank_id, exc)
    return out


def require(db: Session, bank_id: Optional[UUID]) -> None:
    """Raises KeyUnavailable when this customer holds their own key and it cannot be used. For routes that give work to a worker."""
    ident = own_key(db, bank_id)
    if ident is not None:
        with using(db):
            data_key(ident)
