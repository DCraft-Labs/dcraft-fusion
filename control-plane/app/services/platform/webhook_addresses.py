"""Where the sender of a webhook delivers.

Every source has an address of its own: ``/hooks/<address>/<name>``. The address is made from the ID of
the source, so nobody can guess it and nobody can choose it. Sources from before had only
``/hooks/<name>``. They keep that as well until their name changes, and nobody can take it any more:
a new source never gets one, and of two old sources with one name the older one has it.
"""
from __future__ import annotations

import hashlib
from typing import Any, Dict, Iterable, Optional, Set
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connector import ConnectorDefinition
from app.models.source_destination import Source
from app.services.platform import connect_settings

KIND = "webhook"
OWN = "own_address"  # in the settings of a source that never had, or gave up, the short address


def settle(kind: str, sealed: Dict[str, Any], before: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    """The settings to store. Only a source from before that keeps its name keeps its short address."""
    if kind != KIND:
        return sealed
    keeps = before is not None and not before.get(OWN) and before.get("endpoint") == sealed.get("endpoint")
    return {**{k: v for k, v in sealed.items() if k != OWN}, **({} if keeps else {OWN: True})}


def address(source_id: UUID) -> str:
    return hashlib.sha256(f"webhook address of {source_id}".encode()).hexdigest()[:32]


def short(db: Session) -> Set[UUID]:
    """The sources that also receive at ``/hooks/<name>``."""
    rows = (db.query(Source.source_id, Source.config).join(Source.connector_definition)
            .filter(ConnectorDefinition.connector_type == KIND, Source.is_deleted.is_(False))
            .order_by(Source.created_at, Source.source_id))
    owner: Dict[str, UUID] = {}
    for source_id, config in rows:
        stored = connect_settings.of(config) or {}
        if stored.get("endpoint") and not stored.get(OWN):
            owner.setdefault(stored["endpoint"], source_id)
    return set(owner.values())


def for_service(source: Source, plain: Dict[str, Any], owners: Iterable[UUID]) -> Dict[str, Any]:
    """The settings of a webhook for the connect service, which decides nothing about addresses itself."""
    return {**{k: v for k, v in plain.items() if k != OWN}, "address": address(source.source_id), "short_address": source.source_id in owners}


def paths(db: Session, source: Source) -> Dict[str, Optional[str]]:
    name = (connect_settings.of(source.config) or {}).get("endpoint", "")
    return {"path": f"/hooks/{address(source.source_id)}/{name}", "old_path": f"/hooks/{name}" if source.source_id in short(db) else None}
