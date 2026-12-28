"""The "do not load again" list: written before an erasure deletes, read by the Go sink."""
from __future__ import annotations

from datetime import datetime, timedelta
from typing import Any, Dict, Iterable, List, Optional
from uuid import UUID

from sqlalchemy import text
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.platform import NO_BANK, Finding, SuppressedPerson
from app.models.system import Alert
from app.services.platform import privacy_carry, privacy_known, privacy_sealed
from app.services.platform.privacy import now, owned
from app.services.platform.privacy_models import SuppressionCheck
from app.services.platform.privacy_tables import LakeTable, survey

# A sink may commit with a list for this long after asking for it. An erasure starts
# deleting only after ERASE_AFTER, when no sink can still be working from an older list.
VALID_FOR = timedelta(seconds=150)
ERASE_AFTER = timedelta(seconds=180)
ALERT_TYPE = "erased_person_returned"


def suppress(db: Session, *, bank_id: Optional[UUID], request_id: UUID, person_hash: str,
             tables: Iterable[LakeTable], created_by: Optional[UUID]) -> int:
    """Add the person to the list of every table. Joins the caller's transaction."""
    at, rows, tables = now(), 0, list(tables)
    made_for = privacy_carry.made_for(db, bank_id, tables)
    for table in tables:
        facts = made_for[table.table_ref]
        if not facts["sources"]:  # nothing writes it now: an earlier entry may know where it came from
            facts = {"person_column": facts["person_column"]}
        # A table nobody writes today still gets an entry, for connections added later.
        for connection_id in {f.connection_id for f in table.feeds} or {UUID(NO_BANK)}:
            values = dict(bank_id=bank_id, connection_id=connection_id, table_ref=table.table_ref,
                          person_hash=person_hash, erasure_request_id=request_id, created_by=created_by, **facts)
            db.execute(insert(SuppressedPerson).values(**values).on_conflict_do_update(
                index_elements=privacy_carry.SAME_ENTRY,
                set_={"erasure_request_id": request_id, "released_by": None, "released_at": None, "release_requested_by": None,
                      "release_requested_at": None, "updated_at": at, **facts}))
            rows += 1
    return rows


def let_in_again(db: Session, request_id: UUID, table_refs: Iterable[str]) -> None:
    """Tables a request leaves out because of a legal hold: their data must be kept, so it must also go on arriving."""
    refs = list(table_refs)
    if refs:
        db.query(SuppressedPerson).filter(
            SuppressedPerson.erasure_request_id == request_id, SuppressedPerson.table_ref.in_(refs), SuppressedPerson.released_at.is_(None),
        ).update({"released_at": now()}, synchronize_session=False)


def record_position(db: Session, request_id: UUID, table_ref: str, position: Any) -> None:
    if isinstance(position, dict) and position:
        db.query(SuppressedPerson).filter(
            SuppressedPerson.erasure_request_id == request_id, SuppressedPerson.table_ref == table_ref,
        ).update({"erased_at_pos": position}, synchronize_session=False)


def list_for(db: Session, conn: Connection, reader: str) -> Dict[str, Any]:
    """What the sink of one connection must keep out. Commits the time of the check."""
    privacy_known.remember(db, connection=conn)
    live = owned(db.query(SuppressedPerson), SuppressedPerson, conn.bank_id).filter(SuppressedPerson.released_at.is_(None))
    tables: Dict[str, Dict[str, Any]] = {}
    writes = None  # nobody is on the list
    sealed = privacy_sealed.plans(db, conn)
    if sealed or db.query(live.exists()).scalar():
        mine = {ref: t for ref, t in survey(db, conn.bank_id).items() if any(f.connection_id == conn.connection_id for f in t.feeds)}
        writes = sorted(mine)
        privacy_carry.carry(db, conn, mine)
        fields = privacy_carry.fields(db, conn.bank_id, mine, conn.connection_id)
        for ref, field in fields.items():
            tables[ref] = {"person_field": field.name, "people": []}
            if field.name is None:  # the writers stop on it
                tables[ref]["reason"] = field.reason
        for ref, person in live.with_entities(SuppressedPerson.table_ref, SuppressedPerson.person_hash).filter(
                SuppressedPerson.table_ref.in_(fields)).distinct():
            tables[ref]["people"].append(person)
    stamp = insert(SuppressionCheck).values(connection_id=conn.connection_id, reader=reader[:255], checked_at=text("now()"))
    db.execute(stamp.on_conflict_do_update(index_elements=["connection_id"],
                                           set_={"reader": reader[:255], "checked_at": text("now()")}))
    db.commit()
    return {"valid_for_seconds": int(VALID_FOR.total_seconds()), "tables": tables, **({"sealed": sealed} if sealed else {}),
            "writes": writes}  # a writer that meets another table asks again before it writes


def unguarded(db: Session, bank_id: Optional[UUID], connection_ids: Iterable[UUID], since: datetime) -> List[UUID]:
    """Active connections whose writer has not loaded the list since then."""
    ids = list(connection_ids)
    if not ids:
        return []
    active = {c for (c,) in owned(db.query(Connection.connection_id), Connection, bank_id).filter(
        Connection.connection_id.in_(ids), Connection.is_deleted.is_(False), Connection.status == "active")}
    seen = {c for (c,) in db.query(SuppressionCheck.connection_id).filter(
        SuppressionCheck.connection_id.in_(ids), SuppressionCheck.checked_at >= since)}
    return sorted(active - seen, key=str)


def record_held(db: Session, conn: Connection, table_ref: str, person_hash: str, count: int) -> None:
    """A live change of an erased person was kept out: count it and raise one alert until it is released."""
    row = (owned(db.query(SuppressedPerson), SuppressedPerson, conn.bank_id)
           .filter(SuppressedPerson.table_ref == table_ref, SuppressedPerson.person_hash == person_hash,
                   SuppressedPerson.released_at.is_(None))
           .order_by((SuppressedPerson.connection_id == conn.connection_id).desc()).first())
    if row is None:  # released in the meantime
        return
    at, key = now(), f"held:{row.suppressed_person_id}"
    finding = (owned(db.query(Finding), Finding, conn.bank_id)
               .filter(Finding.module == "privacy", Finding.dedupe_key == key).with_for_update().first())
    if finding is None:
        finding = Finding(bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id, module="privacy", kind=ALERT_TYPE,
                          severity="high", subject=table_ref, dedupe_key=key, status="open",
                          title="An erased person appeared again in the source",
                          detail={"held": 0, "first_seen": at.isoformat()})
        db.add(finding)
    is_new = finding.status != "open" or not finding.detail.get("held")
    finding.status = "open"
    finding.detail = {**finding.detail, "held": int(finding.detail.get("held", 0)) + count,
                      "last_seen": at.isoformat(), "connection_id": str(conn.connection_id),
                      "suppressed_person_id": str(row.suppressed_person_id)}
    if is_new:
        db.add(Alert(connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id,
                     alert_type=ALERT_TYPE, severity="high", title=finding.title,
                     message=f"Changes for an erased person arrived for {table_ref} and were not loaded. "
                             "Release the person on the privacy page if they may be loaded again.",
                     alert_context={"suppressed_person_id": str(row.suppressed_person_id), "table_ref": table_ref}))


def held_changes(db: Session, bank_id: Optional[UUID]) -> Dict[str, Dict[str, Any]]:
    rows = owned(db.query(Finding), Finding, bank_id).filter(
        Finding.module == "privacy", Finding.kind == ALERT_TYPE, Finding.status == "open")
    return {str(f.detail.get("suppressed_person_id")): f.detail for f in rows}


def release(db: Session, row: SuppressedPerson, user_id: UUID) -> int:
    """Let the person be loaded into this table again. Returns how many changes had been held."""
    at, held = now(), 0
    rows = (owned(db.query(SuppressedPerson), SuppressedPerson, row.bank_id)
            .filter(SuppressedPerson.table_ref == row.table_ref, SuppressedPerson.person_hash == row.person_hash,
                    SuppressedPerson.released_at.is_(None)).with_for_update().all())
    for r in rows:  # the list applies to the table, whichever connection writes it
        r.released_by, r.released_at = user_id, at
        finding = (owned(db.query(Finding), Finding, row.bank_id)
                   .filter(Finding.module == "privacy", Finding.dedupe_key == f"held:{r.suppressed_person_id}").first())
        if finding is not None and finding.status == "open":
            held += int(finding.detail.get("held", 0))
            finding.status, finding.detail = "resolved", {**finding.detail, "held": 0}
    return held
