"""Where the keys that protect a customer's data may be: only in certain regions, such as the EU or India.

Three kinds of key: those a customer holds in their own key service (package ``app.services.keys``), the key of the
installation (ENCRYPTION_KEY) for a customer without one, and the KMS key that encrypts the files of a lake.
A region is only proven when the address of the key names it. Otherwise a person typed it, and the screen says so.
"""
from __future__ import annotations

import logging
import re
from typing import Any, Dict, List, NamedTuple, Optional, Sequence
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy.orm import Session, joinedload

from app.models.connection import Connection
from app.models.platform import ModuleSetting
from app.models.source_destination import Destination
from app.services.platform import access_alerts, policyd
from app.services.platform import residency_places as places
from app.services.platform.access_tables import mine

try:
    from app.services import keys as customer_keys
except ImportError:  # an installation without the module for customers' own keys
    customer_keys = None

log = logging.getLogger(__name__)
ALERT = "key_outside_region"
_ARN = re.compile(r"arn:aws[a-z-]*:kms:([a-z0-9-]+):\d{12}:(?:key|alias)/.+")
_seen: Dict[tuple, bool] = {}  # what the policy service said; the same question always has the same answer


class Rule(NamedTuple):
    mode: str  # watch | enforce
    regions: List[str]
    installation: Optional[str]  # where the key of the installation is, typed by a person


class Key(NamedTuple):
    name: str
    kind: str  # customer | installation | lake
    region: Optional[str]
    country: Optional[str]
    proven: bool
    in_use: bool
    destination_id: Optional[UUID] = None


def rule_of(options: Optional[Dict[str, Any]]) -> Optional[Rule]:
    o = options or {}
    if o.get("key_mode") not in ("watch", "enforce") or not isinstance(o.get("key_regions"), list) or not o["key_regions"]:
        return None
    return Rule(o["key_mode"], [str(r) for r in o["key_regions"]], str(o.get("installation_key_region") or "").strip() or None)


def rule(db: Session, bank_id: Optional[UUID]) -> Optional[Rule]:
    row = mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "residency").first()
    return rule_of(row.options) if row is not None and row.enabled else None


def _allowed(patterns: Sequence[str], names: Sequence[str]) -> bool:
    """Whether one of the names of a place is allowed. Raises ``policyd.Unavailable``."""
    asked = tuple(sorted(patterns))
    missing = [n for n in names if (asked, n) not in _seen]
    if missing:
        if len(_seen) > 5000:
            _seen.clear()
        _seen.update({(asked, n): yes for n, yes in policyd.allowed(asked, names).items()})
    return any(_seen[asked, n] for n in names)


def why_not(r: Rule, key: Key) -> Optional[str]:
    """Raises ``policyd.Unavailable``."""
    names = [n for n in (key.region, key.country) if n]
    if not names:
        hint = ". Type it under Residency, Encryption keys" if key.kind == "installation" else ""
        return f"Nobody knows in which region {key.name} is{hint}"
    if _allowed(r.regions, names):
        return None
    return f"{key.name[0].upper()}{key.name[1:]} is in {key.region or key.country}. Allowed: {', '.join(r.regions)}"


def installation_key(r: Optional[Rule], in_use: bool = True) -> Key:
    return Key("the key of this installation", "installation", r.installation if r else None, None, False, in_use)


def _lake_key(dest: Destination, known: Dict[str, Any]) -> Optional[Key]:
    cfg = places.spot_of(dest).config
    ident = str(cfg.get("sse_kms_key_id") or "").strip()
    if str(cfg.get("sse_type") or "").lower() not in ("sse-kms", "dsse-kms") or not ident:
        return None
    name, arn = f'the KMS key of the destination "{dest.destination_name}"', _ARN.fullmatch(ident)
    if arn:
        return Key(name, "lake", arn[1], None, True, True, dest.destination_id)
    # S3 uses only keys of the bucket's own region, so a key without an address is where the bucket is.
    at = places.regions(known.get(f"destination:{dest.destination_id}"))
    return Key(name, "lake", at[0] if len(at) == 1 else None, None, False, True, dest.destination_id)


def every(db: Session, bank_id: Optional[UUID], r: Optional[Rule]) -> List[Key]:
    own = customer_keys.places(db, bank_id) if customer_keys else []
    out = [Key(f'the key "{k.name}"', "customer", k.region, k.country, bool(k.proven), bool(k.in_use)) for k in own]
    if not any(k.in_use for k in out):
        out.append(installation_key(r))
    known = places.saved(db, bank_id)
    lakes = (mine(db.query(Destination).options(joinedload(Destination.connector_definition)), Destination, bank_id)
             .filter(Destination.is_deleted.is_(False)).order_by(Destination.destination_name))
    return out + [k for k in (_lake_key(d, known) for d in lakes) if k]


def require(db: Session, bank_id: Optional[UUID], destination: Destination) -> None:
    """Refuse a connection while a key that protects it is outside. In watch mode the regular look reports it."""
    r = rule(db, bank_id)
    if r is None or r.mode != "enforce":
        return
    if places.spot_of(destination).config.get("sse_kms_key_id"):
        places.look(db, bank_id, places.spot_of(destination))
    try:
        bad = [why for k in every(db, bank_id, r) if k.in_use and k.destination_id in (None, destination.destination_id)
               for why in [why_not(r, k)] if why]
    except policyd.Unavailable as exc:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=(
            f"The rule on the regions of encryption keys cannot be checked now, so nothing was changed: {exc}")) from exc
    if bad:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"A rule forbids encryption keys in this region. {'; '.join(bad)}.")


def shown(db: Session, bank_id: Optional[UUID], options: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """The rule and every key with what the rule says about it. Raises ``policyd.Unavailable``."""
    r, o = rule_of(options), options or {}
    return {"mode": r.mode if r else "off", "regions": o.get("key_regions") or [], "installation_region": o.get("installation_key_region"),
            "own_keys": customer_keys is not None,
            "keys": [{"name": k.name, "kind": k.kind, "region": k.region or k.country, "proven": k.proven, "in_use": k.in_use,
                      "problem": why_not(r, k) if r else None} for k in every(db, bank_id, r)]}


def report(db: Session, bank_id: Optional[UUID]) -> None:
    """One alert per customer. Joins the caller's transaction. Raises ``policyd.Unavailable``."""
    r, key = rule(db, bank_id), str(bank_id or "-")
    bad = [why for k in every(db, bank_id, r) if k.in_use for why in [why_not(r, k)] if why] if r else []
    if not bad:
        return access_alerts.close(db, ALERT, key, "Every key is where the rule wants it")
    running = mine(db.query(Connection), Connection, bank_id).filter(Connection.is_deleted.is_(False), Connection.status == "active").count()
    refused = r.mode == "enforce"
    what = (f"No connection can be started or changed until this is corrected. {running} that run already go on, unless they use a customer's own "
            "key that is no longer allowed." if refused else "The rule is only being watched, so nothing was stopped.")
    access_alerts.raise_(db, ALERT, key, bank_id=bank_id, severity="critical" if refused else "warning",
                         title="An encryption key is in a region that is not allowed", message="\n".join([what, *bad[:20]]), context={"keys": len(bad)})


def check(db: Session, bank_id: Optional[UUID], place: Any) -> Optional[str]:
    """For the module of customers' own keys: may a key be at this place? None as the place is the key of the installation."""
    r = rule(db, bank_id)
    if r is None or r.mode != "enforce":
        return None
    key = installation_key(r) if place is None else Key("this key", "customer", place.region, place.country, bool(place.proven), True)
    try:
        return why_not(r, key)
    except policyd.Unavailable as exc:
        # It asks every minute. While the policy service is away, a key that was allowed stays so; a new one has to wait.
        if place is not None and any(k.in_use and k.state != "forbidden" and k.provider == place.provider and k.region == place.region
                                     for k in customer_keys.places(db, bank_id)):
            log.warning("The region of a customer's key was not checked: %s", exc)
            return None
        return f"The rule on the regions of keys cannot be checked now: {exc}"


if customer_keys is not None and check not in customer_keys.CHECKS:
    customer_keys.CHECKS.append(check)
