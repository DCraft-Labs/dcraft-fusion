"""Keeps how the lineage of every table was, from one change to the next."""
from __future__ import annotations

import hashlib
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.orm import Session

from app.models.lineage import LineageVersion
from app.services.platform import evidence, lineage_graph


def digest(body: Dict[str, Any]) -> str:
    """A new name of a connection or system is not a new version."""
    plain = {**body, "connection": body["connection"]["id"], **{k: {**body[k], "name": ""} for k in ("source", "destination")}}
    return hashlib.sha256(evidence.canonical(plain).encode()).hexdigest()


def current(db: Session, bank_id: Any = ...) -> List[Dict[str, Any]]:
    """As the settings are at this moment. ``bank_id`` left out: of all customers."""
    found = lineage_graph.live(db, bank_id)
    schemas = lineage_graph.newest_schemas(db, {c.connection_id for _, c in found})
    return [{"stream_id": s.stream_id, "connection_id": c.connection_id, "bank_id": c.bank_id, "valid_from": None,
             "body": lineage_graph.describe(s, c, schemas.get((c.connection_id, s.source_schema_name or "", s.source_table_name)))}
            for s, c in found]


def refresh(db: Session) -> Dict[str, int]:
    """Start a version where something changed, and end those of tables that are gone. Commits."""
    now, kept = datetime.now(timezone.utc), {"new": 0, "ended": 0}
    # Only what is needed to compare: the bodies of all tables together can be large.
    before = {i: (version, d) for i, version, d in db.query(LineageVersion.stream_id, LineageVersion.version_id, LineageVersion.digest)
              .filter(LineageVersion.valid_to.is_(None))}
    for item in current(db):
        version, old = before.pop(item["stream_id"], (None, None))
        new = digest(item["body"])
        if new == old:
            continue
        if version is not None:
            _end(db, version, now)
            db.flush()
        db.add(LineageVersion(bank_id=item["bank_id"], stream_id=item["stream_id"], connection_id=item["connection_id"], digest=new,
                              body=item["body"], valid_from=now))
        kept["new"] += 1
    for version, _ in before.values():
        _end(db, version, now)
        kept["ended"] += 1
    db.commit()
    return kept


def _end(db: Session, version_id: UUID, at: datetime) -> None:
    db.query(LineageVersion).filter(LineageVersion.version_id == version_id).update({"valid_to": at}, synchronize_session=False)


def _mine(db: Session, bank_id: Optional[UUID], *what: Any):
    return db.query(*(what or (LineageVersion,))).filter(
        LineageVersion.bank_id.is_(None) if bank_id is None else LineageVersion.bank_id == bank_id)


def at(db: Session, bank_id: Optional[UUID], moment: Optional[datetime]) -> List[Dict[str, Any]]:
    """Every table as it was then; without a moment, as it is now."""
    if moment is None:
        return current(db, bank_id)
    rows = _mine(db, bank_id).filter(LineageVersion.valid_from <= moment, (LineageVersion.valid_to.is_(None)) | (LineageVersion.valid_to > moment))
    return [{"stream_id": r.stream_id, "connection_id": r.connection_id, "bank_id": r.bank_id, "valid_from": r.valid_from, "body": r.body}
            for r in rows.order_by(LineageVersion.stream_id)]


def recorded_since(db: Session, bank_id: Optional[UUID]) -> Optional[datetime]:
    return _mine(db, bank_id, func.min(LineageVersion.valid_from)).scalar()


def of_table(db: Session, bank_id: Optional[UUID], stream_id: UUID, limit: int = 100) -> List[Dict[str, Any]]:
    """The versions of one table, newest first, each with what changed from the one before."""
    rows = (_mine(db, bank_id).filter(LineageVersion.stream_id == stream_id).order_by(LineageVersion.valid_from.desc()).limit(limit + 1).all())
    older = [*rows[1:], None]
    return [{"version_id": r.version_id, "valid_from": r.valid_from, "valid_to": r.valid_to, "changes": changes(o.body if o else None, r.body)}
            for r, o in list(zip(rows, older))[:limit]]


def changes(old: Optional[Dict[str, Any]], new: Dict[str, Any]) -> List[str]:
    if old is None:
        return ["First version that was recorded"]
    out = []
    for key, name in (("source", "source"), ("destination", "destination")):
        if any(old[key].get(k) != new[key].get(k) for k in ("kind", "namespace", "dataset")):
            out.append(f"Another {name}")
    if old["enabled"] != new["enabled"]:
        out.append("Switched on" if new["enabled"] else "Switched off")
    before, after = ({(t["table_ref"], c["name"]): c for t in b["targets"] for c in t["columns"]} for b in (old, new))
    if gone := [c for _, c in before.keys() - after.keys()]:
        out.append(f"Columns gone: {', '.join(sorted(gone))}")
    if added := [c for _, c in after.keys() - before.keys()]:
        out.append(f"New columns: {', '.join(sorted(added))}")
    if other := [k[1] for k in before.keys() & after.keys() if before[k]["from"] != after[k]["from"] or before[k]["sure"] != after[k]["sure"]]:
        out.append(f"Made from something else: {', '.join(sorted(other))}")
    if types := [k[1] for k in before.keys() & after.keys() if before[k]["type"] != after[k]["type"]]:
        out.append(f"Another type: {', '.join(sorted(types))}")
    return out or ["The steps or settings changed, the origin of the columns did not"]
