"""Queries go to the engine in the region of their tables. The policy service chooses and refuses."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.source_destination import Destination
from app.services.platform import access_tables, policyd, residency_map, upkeep_destinations
from app.services.platform import residency_places as places
from app.services.platform.access_tables import mine
from app.services.platform.privacy_tables import stream_target


def mode(options: Optional[Dict[str, Any]]) -> str:
    value = (options or {}).get("region_routing")
    return value if value in ("watch", "enforce") else "off"


def shared(options: Optional[Dict[str, Any]]) -> List[str]:
    value = (options or {}).get("shared_tables")
    return [str(v) for v in value] if isinstance(value, list) else []


def table_regions(db: Session, bank_id: Optional[UUID]) -> Dict[str, List[str]]:
    """Every region a table of this name is in. More than one: its copies are in several places, or it is
    not certain where it is, and then no engine may take it for its own."""
    out = {ref: set(regions) for ref, regions in residency_map._stored(db, bank_id, access_tables.load(db, bank_id)).items()}
    known = places.saved(db, bank_id)
    rows = (mine(db.query(Stream, Destination), Connection, bank_id)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Stream.is_enabled.is_(True), Connection.is_deleted.is_(False), Destination.is_deleted.is_(False)))
    for stream, dest in rows:
        if upkeep_destinations.is_lake(dest):
            out.setdefault(stream_target(stream, dest), set()).update(places.regions(known.get(f"destination:{dest.destination_id}")))
    return {ref: sorted(regions) for ref, regions in out.items() if regions}


def shown(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    """The setting, and the tables no engine can read at present. Raises ``policyd.Unavailable`` while it is on."""
    row = residency_map.setting(db, bank_id)
    options = row.options if row else {}
    out: Dict[str, Any] = {"mode": mode(options), "shared_tables": shared(options), "tables": 0, "without_engine": []}
    if out["mode"] == "off":
        return out
    refs = sorted({*access_tables.load(db, bank_id), *table_regions(db, bank_id)})
    answers: Dict[str, Any] = {}
    for start in range(0, len(refs), policyd.BATCH):
        answers.update(policyd.post("/v1/queryflux/route", {"engines": [], "tables": refs[start:start + policyd.BATCH], "each": True}, 30.0).get("tables") or {})
    out["tables"] = len(refs)
    out["without_engine"] = [{"table_ref": ref, "reason": a["reason"]} for ref, a in sorted(answers.items()) if a.get("reason")]
    return out
