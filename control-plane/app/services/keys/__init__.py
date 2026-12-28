"""Keys: one data key per customer, protected by a key that the customer may hold themselves, and one key per person.

Other modules use what is named here. ``wave4/keys-interface.md`` in the notes and contract/README.md describe it.
"""
from __future__ import annotations

from typing import List, NamedTuple, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import KeyReference
from app.services.keys.countries import country_of
from app.services.keys.sealed import Fixed
from app.services.keys.store import CHECKS, PURPOSE, KeyUnavailable, require, usable

__all__ = ["CHECKS", "Fixed", "KeyPlace", "KeyUnavailable", "places", "require", "tokens", "usable"]


class KeyPlace(NamedTuple):
    key_reference_id: UUID
    name: str
    provider: str  # aws_kms | azure_kv | gcp_kms | vault
    region: Optional[str]
    country: Optional[str]  # ISO code; "EU" for a place in several of its countries; None when nobody knows
    proven: bool  # the address itself names the region; otherwise a person entered it and nobody can check it
    state: str  # working | withdrawn | unreachable | forbidden (one of CHECKS says no)
    in_use: bool


def places(db: Session, bank_id: Optional[UUID]) -> List[KeyPlace]:
    """Where the customer's own keys are. Empty: ENCRYPTION_KEY of the installation protects this customer."""
    from app.services.keys.store import active
    now = active(db, bank_id)
    rows = db.query(KeyReference).filter(KeyReference.purpose == PURPOSE, KeyReference.active.is_(True),
                                         KeyReference.bank_id.is_(None) if bank_id is None else KeyReference.bank_id == bank_id)
    return [KeyPlace(r.key_reference_id, r.name, r.provider, r.region, country_of(r.provider, r.region), r.provider in ("aws_kms", "gcp_kms"), r.state,
                     bool(now and now.key_reference_id == r.key_reference_id)) for r in rows.order_by(KeyReference.created_at)]


def tokens(db: Session, bank_id: Optional[UUID]) -> Fixed:
    """Makes and opens the tokens of this customer. The caller decides and records who may open them."""
    from app.services.keys.people import TOKENS, fixed_key
    return Fixed(fixed_key(db, bank_id, TOKENS))
