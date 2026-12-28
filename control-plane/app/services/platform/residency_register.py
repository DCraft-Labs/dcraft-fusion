"""The register of transfers: which data every connection sends from where to where, and why.

The facts are worked out each time. Only what a person wrote about a transfer is stored.
"""
from __future__ import annotations

import csv
import io
from collections import defaultdict
from typing import Any, Dict, List, Optional, Set, Tuple
from uuid import UUID

from sqlalchemy.orm import Session, joinedload

from app.models.connection import Connection
from app.models.governance import TransferNote
from app.models.platform import ColumnTag
from app.models.source_destination import Source
from app.services.platform import policyd, residency_copies, residency_places as places
from app.services.platform.access_log import _cell
from app.services.platform.access_tables import mine

WRITTEN = ("purpose", "legal_basis", "safeguard", "recipient")
FIELDS = ("connection", "status", "tables", "personal_columns", "kinds", "unchecked", "from", "from_region", "from_country", "to", "to_region",
          "to_country", "crosses_border", "allowed", "reason", *WRITTEN, "updated_by")


def build(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """One row for each connection and place it sends to. Raises ``Unavailable``."""
    connections = (mine(db.query(Connection), Connection, bank_id).options(joinedload(Connection.source).joinedload(Source.connector_definition))
                   .filter(Connection.is_deleted.is_(False)).order_by(Connection.connection_name).all())
    sent = residency_copies.build(db, bank_id, connections)
    answers = policyd.may_copy(bank_id, [s.copy for s in sent])
    known = places.saved(db, bank_id)
    notes = {(n.connection_id, n.place): n for n in mine(db.query(TransferNote), TransferNote, bank_id)}
    tags: Dict[str, Dict[str, List[ColumnTag]]] = defaultdict(lambda: defaultdict(list))
    for tag in mine(db.query(ColumnTag), ColumnTag, bank_id):
        tags[tag.table_ref][tag.column_name.lower()].append(tag)

    groups: Dict[Tuple[UUID, str], List[Tuple[residency_copies.Sent, Dict[str, Any]]]] = defaultdict(list)
    for item, answer in zip(sent, answers):
        groups[item.connection.connection_id, item.spots[0].place].append((item, answer))
    out = []
    for (connection_id, place), items in groups.items():
        conn, spot, note = items[0][0].connection, items[0][0].spots[0], notes.get((connection_id, place))
        source = places.spot_of(conn.source)
        verdict = next((_verdict(a) for _, a in items if not _verdict(a)["allowed"]), {"allowed": True, "enforced": False, "reason": ""})
        out.append({"connection_id": connection_id, "connection": conn.connection_name, "status": conn.status, "place": place,
                    "tables": sorted({i.copy["refs"][0] if i.copy["refs"] else i.copy["names"][0] for i, _ in items}), **_data(items, tags),
                    "from": source.label, "from_regions": places.regions(known.get(source.place)), "to": spot.label,
                    "to_regions": items[0][0].copy["places"][0]["regions"], **verdict,
                    **{f: getattr(note, f) if note else None for f in WRITTEN},
                    "updated_by": note.updated_by if note else None, "updated_at": note.updated_at if note else None})
    _countries(out)
    return sorted(out, key=lambda r: (r["crosses_border"] is False, r["connection"].lower(), r["to"]))


def _verdict(answer: Dict[str, Any]) -> Dict[str, Any]:
    if answer["decision"] == "deny":
        return {"allowed": False, "enforced": True, "reason": answer.get("reason") or ""}
    watched = next((w for w in answer.get("watched") or [] if w["decision"] == "deny"), None)
    return {"allowed": watched is None, "enforced": False, "reason": (watched or {}).get("reason") or ""}


def _data(items, tags) -> Dict[str, Any]:
    """Which personal columns are sent. ``unchecked`` counts columns nobody has decided on; None: not known how many."""
    personal: Set[str] = set()
    kinds: Set[str] = set()
    unchecked: Optional[int] = 0
    for item, _ in items:
        found = {}
        for ref in item.copy["refs"]:
            for column, rows in tags.get(ref, {}).items():
                found.setdefault(column, []).extend(rows)
        columns = item.copy["columns"]
        for column in found if columns is None else columns:
            rows = found.get(column, [])
            if any(r.tag != "none" for r in rows):
                personal.add(f"{item.stream.destination_table_name}.{column}".lower())
                kinds.update(r.kind or r.tag for r in rows if r.tag != "none")
        if columns is None:
            unchecked = None
        elif unchecked is not None:
            unchecked += sum(c not in found for c in columns)
    return {"personal_columns": sorted(personal), "kinds": sorted(kinds), "unchecked": unchecked}


def _countries(rows: List[Dict[str, Any]]) -> None:
    names = sorted({r for row in rows for r in [*row["from_regions"], *row["to_regions"]]})
    country = policyd.countries(names) if names else {}
    for row in rows:
        for side in ("from", "to"):
            regions = row[f"{side}_regions"]
            row[f"{side}_countries"] = sorted({country.get(r) or "?" for r in regions})
        a, b = row["from_countries"], row["to_countries"]
        # None: nobody can tell, because a region or its country is missing, or "eu" may be the same country.
        sure = a and b and not {"?"} & {*a, *b}
        row["crosses_border"] = None if not sure or (a != b and "eu" in (*a, *b)) else a != b or len(a) > 1


def note(db: Session, bank_id: Optional[UUID], connection_id: UUID, place: str, who: str, **values: Optional[str]) -> bool:
    """Save what a person wrote. False when there is no such transfer. Joins the caller's transaction."""
    conn = mine(db.query(Connection), Connection, bank_id).filter(
        Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).with_for_update().first()
    if conn is None or place not in {s.spots[0].place for s in residency_copies.build(db, bank_id, [conn])}:
        return False
    row = db.query(TransferNote).filter(TransferNote.connection_id == connection_id, TransferNote.place == place).first()
    if row is None:
        row = TransferNote(bank_id=bank_id, connection_id=connection_id, place=place)
        db.add(row)
    for field in WRITTEN:
        setattr(row, field, (values.get(field) or "").strip() or None)
    row.updated_by = who
    db.flush()
    return True


def as_csv(rows: List[Dict[str, Any]]) -> str:
    out = io.StringIO()
    writer = csv.writer(out)
    writer.writerow(FIELDS)
    for r in rows:
        flat = {**r, "from_region": r["from_regions"], "to_region": r["to_regions"], "from_country": r["from_countries"], "to_country": r["to_countries"],
                "unchecked": "not known" if r["unchecked"] is None else r["unchecked"],
                "crosses_border": {True: "yes", False: "no", None: "not known"}[r["crosses_border"]],
                "allowed": "yes" if r["allowed"] else "no" if r["enforced"] else "no (rule only watches)"}
        writer.writerow([_cell(flat[f]) for f in FIELDS])
    return out.getvalue()
