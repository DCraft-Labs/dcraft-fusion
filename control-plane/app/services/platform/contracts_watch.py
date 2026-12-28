"""Turns what the writers report, changed columns and late copies into alerts that name the owner."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.contracts import ContractReader, DataContract, DataContractCount
from app.services.alerts import measure
from app.services.platform import access_alerts, contracts_store, table_owners
from app.services.platform.connect_tables import ref_of
from app.services.platform.contracts_body import SCHEMA, words
from app.services.table_watch import links_round

ROWS, WAITS, COLUMNS, LATE, LINKS = "contract_rows", "contract_waits", "contract_columns", "contract_late", "contract_links"
QUIET = timedelta(hours=24)


def report(db: Session, connection: Connection, digest: str, checked: List[Dict[str, Any]], waiting: List[Dict[str, Any]]) -> None:
    """One report of a writer. The caller commits."""
    now = datetime.now(timezone.utc)
    rows = {c.contract_id: (c, s, d) for c, s, _, d in contracts_store._rows(db, DataContract.connection_id == connection.connection_id)}
    for item in checked:
        if item["contract_id"] not in rows:
            continue  # it was removed in the meantime
        for rule_id, n in {"": item["rows"], **item["broken"]}.items():
            if n > 0:
                made = pg_insert(DataContractCount).values(contract_id=item["contract_id"], number=item["number"], rule_id=rule_id, day=now.date(), rows=n, last_at=now)
                db.execute(made.on_conflict_do_update(index_elements=["contract_id", "number", "rule_id", "day"],
                                                      set_={"rows": DataContractCount.rows + n, "last_at": now}))
    old = db.get(ContractReader, connection.connection_id, with_for_update=True)
    since = {(w["contract_id"], w["rule_id"]): w["since"] for w in (old.waiting if old else [])}
    present = [{"contract_id": str(w["contract_id"]), "rule_id": w["rule_id"], "rows": w["rows"],
                "since": since.get((str(w["contract_id"]), w["rule_id"]), now.isoformat())} for w in waiting if w["contract_id"] in rows]
    values = {"digest": digest, "waiting": present, "seen_at": now}
    db.execute(pg_insert(ContractReader).values(connection_id=connection.connection_id, **values).on_conflict_do_update(index_elements=["connection_id"], set_=values))
    db.flush()
    for contract, stream, dest in rows.values():
        mine = [w for w in present if w["contract_id"] == str(contract.contract_id)]
        broken = next((i["broken"] for i in checked if i["contract_id"] == contract.contract_id), {})
        _tell_waiting(db, connection, contract, ref_of(stream, dest), mine)
        if any(broken.values()):
            _tell_rows(db, connection, contract, ref_of(stream, dest))


def _raise(db: Session, kind: str, connection: Connection, contract: DataContract, ref: str, severity: str, title: str, message: str) -> None:
    owner = table_owners.of(db, connection.bank_id, ref)
    context = {"table_ref": ref, "contract_id": str(contract.contract_id)}
    if owner:
        context.update(owner_user_id=str(owner["user_id"]), owner=owner["name"])
    access_alerts.raise_(db, kind, str(contract.contract_id), severity=severity, title=title, message=message + table_owners.sentence(owner),
                         connection=connection, context=context)


def _tell_waiting(db: Session, connection: Connection, contract: DataContract, ref: str, waiting: List[Dict[str, Any]]) -> None:
    if not waiting:
        access_alerts.close(db, WAITS, str(contract.contract_id), "The writer goes on")
        return
    why = "; ".join(words(w["rule_id"]) + (f" in {w['rows']} rows" if w["rule_id"] != SCHEMA else "") for w in waiting)
    _raise(db, WAITS, connection, contract, ref, "critical", f"{ref} waits for a decision",
           f"Its data contract says to hold the table: {why}. Nothing is lost: the changes of this connection wait in Redis until somebody decides on the page Data contracts.")


def _tell_rows(db: Session, connection: Connection, contract: DataContract, ref: str) -> None:
    found = contracts_store.counts(db, [contract], days=1)[contract.contract_id]["broken"]
    if found:
        text = "; ".join(f"{words(rule)} in {c['rows']} rows" for rule, c in sorted(found.items()))
        _raise(db, ROWS, connection, contract, ref, "warning", f"Rows of {ref} break its data contract", f"Today: {text}.")


def behind_minutes(db: Session, connection: Connection) -> Optional[float]:
    """How far the copy can be behind the source. None: it could not be measured."""
    if connection.status != "active":
        return measure._minutes_since(connection.paused_at)
    lag, silent = measure.value(db, "replication_lag_seconds", connection), measure.value(db, "minutes_since_worker_reported", connection)
    known = [v for v in (lag / 60 if lag is not None else None, silent) if v is not None]
    return max(known) if known else None


def tick(db: Session) -> None:
    """Columns that changed, copies that are late, and rows that are fine again. Commits."""
    rows = contracts_store.all_enabled(db)
    broken, behind = contracts_store.broken_now(db, rows), {}
    now = datetime.now(timezone.utc)
    for contract, stream, conn, dest in rows:
        ref, key = ref_of(stream, dest), str(contract.contract_id)
        if texts := broken[contract.contract_id]:
            _raise(db, COLUMNS, conn, contract, ref, "critical", f"The columns of {ref} are not as agreed", " ".join(texts))
        else:
            access_alerts.close(db, COLUMNS, key, "The columns are as agreed again")
        limit = contract.body.get("fresh_minutes")
        if limit and conn.connection_id not in behind:
            behind[conn.connection_id] = behind_minutes(db, conn)
        late = behind.get(conn.connection_id) if limit else 0.0
        if limit and late is not None and late > limit:
            _raise(db, LATE, conn, contract, ref, "critical", f"{ref} is behind its source for too long",
                   f"It can be {late:.0f} minutes behind. Its data contract allows {limit}.")
        elif late is not None:  # not measured: neither late nor fine
            access_alerts.close(db, LATE, key, "The copy is as fresh as agreed again")
        name = f"{stream.source_schema_name or ''}.{stream.source_table_name}".lstrip(".")
        if contract.body.get("links_hold") and (found := links_round.broken(db, conn.connection_id, name)):
            _raise(db, LINKS, conn, contract, ref, "warning", f"Rows of {ref} point at rows that do not exist",
                   "; ".join(links_round.words(link) for link in found) + ". Its data contract does not allow this.")
        else:
            access_alerts.close(db, LINKS, key, "No row points at nothing any more")
        last = max((c["last_at"] for c in contracts_store.counts(db, [contract], days=2)[contract.contract_id]["broken"].values()), default=None)
        if last is None or now - last > QUIET:
            access_alerts.close(db, ROWS, key, "No row broke the contract for a day")
    _close_of_others(db, {str(c.contract_id) for c, *_ in rows})
    db.commit()


def _close_of_others(db: Session, watched: set) -> None:
    """Contracts that were switched off or removed."""
    from app.models.system import Alert
    for kind, context in db.query(Alert.alert_type, Alert.alert_context).filter(
            Alert.alert_type.in_((ROWS, WAITS, COLUMNS, LATE, LINKS)), Alert.resolved.is_(False)).all():
        if (context or {}).get("key") not in watched:
            access_alerts.close(db, kind, context["key"], "The contract was switched off or removed")
