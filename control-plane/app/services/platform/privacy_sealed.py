"""Tables whose personal columns are stored encrypted with one key per person (``app/services/keys``).

``TableRule.sealed`` is ``{"columns": [...], "hashed": [...], "ever": true}``. The writers get the plan together with the
do-not-load list. ``ever`` stays when the option is switched off, because old rows are still encrypted.

An erasure looks for the person twice in such a table: in the column itself, for rows from before the option, and in
its hash column. When everything is gone the keys of the person are destroyed, which also reaches backups.
"""
from __future__ import annotations

from typing import Any, Dict, Iterable, List, NamedTuple, Optional, Set, Tuple
from uuid import UUID

from fastapi import HTTPException, status
from sqlalchemy import text
from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.platform import ErasureRequest, LakeTableStat, TableRule
from app.models.source_destination import Destination
from app.services.keys import people
from app.services.keys.models import PersonKey
from app.services.keys.sealed import hash_column, value_hash
from app.services.platform import privacy, privacy_events, privacy_spelling
from app.services.platform.privacy import owned
from app.services.platform.privacy_copies import columns_of
from app.services.platform.privacy_models import KnownCopy
from app.services.platform.privacy_tables import POSTGRES, LakeTable, children_of, engine_of, source_field, steps_of, stream_target, survey

MISFITS = "_cdc_misfits"  # where the lake writer keeps values that did not fit
HASH = "hash"  # in the payload of a job that looks into the hash column
NO_CHILD = "A step makes a second table from this one, which would hold the same values in clear"
NO_OUTBOX = "This table is read as events (outbox), and the tables that they go to would hold the same values in clear. Encrypt the columns of those tables"
NO_POSTGRES = "The PostgreSQL destination cannot store encrypted columns. The lake and the other destinations can"
_TEXT = "string"


class Refused(ValueError):
    pass


class Plan(NamedTuple):
    columns: List[str]
    hashed: List[str]
    notes: List[str]  # what the person who decides should know


def _any(db: Session, bank_id: Optional[UUID]) -> Dict[str, Dict[str, Any]]:
    """Rules with the option, by table. One small query when nobody uses it."""
    rows = owned(db.query(TableRule.table_ref, TableRule.person_key, TableRule.sealed), TableRule, bank_id).filter(text("table_rules.sealed <> '{}'::jsonb"))
    return {ref: {**(sealed or {}), "person": person} for ref, person, sealed in rows}


def plan_of(rule: Dict[str, Any]) -> Optional[Dict[str, Any]]:
    if not rule.get("columns") or not rule.get("person"):
        return None
    return {"person": rule["person"], "columns": [*rule["columns"], MISFITS], "hashed": rule.get("hashed") or []}


def plans(db: Session, conn: Connection) -> Dict[str, Dict[str, Any]]:
    """What the writers of this connection encrypt, by table."""
    rules = _any(db, conn.bank_id)
    if not rules:
        return {}
    known = survey(db, conn.bank_id)
    return {ref: plan for ref, rule in rules.items() if (plan := plan_of(rule)) and ref in known
            and any(f.connection_id == conn.connection_id for f in known[ref].feeds)}


def plan_for(db: Session, bank_id: Optional[UUID], table_ref: str) -> Optional[Dict[str, Any]]:
    """For a job on one table: also when the option was switched off, because its columns are still there."""
    rule = _any(db, bank_id).get(table_ref)
    if not rule:
        return None
    return plan_of(rule) or ({"person": rule["person"], "columns": rule.get("was") or [], "hashed": rule.get("was_hashed") or []}
                             if rule.get("ever") and rule["person"] else None)


def passes(db: Session, bank_id: Optional[UUID], table: LakeTable) -> List[Tuple[str, str]]:
    """(suffix of the plan entry, column) for each time a person is looked for in this table."""
    out = [("", table.person_key or "")]
    plan = plan_for(db, bank_id, table.table_ref)
    if plan and plan["person"].lower() in [c.lower() for c in plan["hashed"]]:
        out.append((f"#{HASH}", hash_column(table.person_key or "")))
    return out


# ── Whom a hash column names ────────────────────────────────────────────────
def first_spellings(person: str) -> List[str]:
    """What a writer may have hashed for this person: a value is hashed by the first of its spellings, and the person
    may be known by another one."""
    normal = privacy.normalize(person)
    out = [normal, privacy_spelling.plain(person)]
    number = privacy_spelling.plain_number(normal)
    if number is not None:
        out.append(number)
    raw = privacy_spelling._uuid(normal)
    if raw is not None:
        for stored in (raw[6:8] + raw[4:6] + raw[:4] + raw[8:], raw[3::-1] + raw[5:3:-1] + raw[7:5:-1] + raw[8:], raw[7::-1] + raw[:7:-1]):
            out.append(privacy_spelling._dashed(stored))
    return list(dict.fromkeys(out))


def hashes_of(person: str) -> List[str]:
    return [privacy.hash_of(s) for s in first_spellings(person)]


def as_stored(db: Session, bank_id: Optional[UUID], hashes: Iterable[str]) -> List[str]:
    """The texts of the hash column for these people. Commits, because the key of the column may be new."""
    key = people.fixed_key(db, bank_id, people.HASH)
    db.commit()
    return [value_hash(key, h) for h in hashes]


def later_hashes(db: Session, bank_id: Optional[UUID], person_hash: str) -> List[str]:
    """For somebody who was erased before and of whom only the hash is left."""
    requests = owned(db.query(ErasureRequest.erasure_request_id), ErasureRequest, bank_id).filter(ErasureRequest.person_hash == person_hash)
    more = owned(db.query(PersonKey.person_hash), PersonKey, bank_id).filter(PersonKey.erasure_request_id.in_(requests.scalar_subquery()))
    return sorted({person_hash, *(h for (h,) in more)})


# ── The end of a key ────────────────────────────────────────────────────────
def destroy(db: Session, req: ErasureRequest, person: str, left_out: Iterable[str]) -> Optional[Dict[str, Any]]:
    """Destroy the keys of this person, unless a legal hold keeps rows that need them. None: no table is encrypted."""
    rules = _any(db, req.bank_id)
    if not rules:
        return None
    kept = sorted(set(left_out) & set(rules))
    if kept:
        return {"destroyed": 0, "kept_because_of": kept, "tables": sorted(rules)}
    gone = people.destroy(db, req.bank_id, hashes_of(person), req.erasure_request_id)
    return {"destroyed": gone, "kept_because_of": [], "tables": sorted(rules), "at": privacy.now().isoformat()}


# ── Choosing the columns ────────────────────────────────────────────────────
def _types(db: Session, table: LakeTable) -> Dict[str, Set[str]]:
    """Types of the stored columns as far as they are known; "made" for one that a transform step makes."""
    out: Dict[str, Set[str]] = {}
    for feed in table.feeds:
        source = {c["name"].lower(): c.get("type") or _TEXT for c in columns_of(db, feed.connection_id, feed.source_schema, feed.source_table)}
        for name, kind in source.items():
            out.setdefault(name, set()).add(kind)
        for step in feed.steps:
            made = step.get("output_column")
            if made:
                out[str(made).lower()] = {"made"}
            elif step.get("column") and step.get("type") == "cast":
                out[str(step["column"]).lower()] = {_TEXT if source_field(str(step["column"]), [step]) else "made"}
    return out


def _was_loaded(db: Session, bank_id: Optional[UUID], table: LakeTable) -> bool:
    return bool(table.old or owned(db.query(LakeTableStat.table_ref), LakeTableStat, bank_id).filter(LakeTableStat.table_ref == table.table_ref).first()
                or owned(db.query(KnownCopy.table_ref), KnownCopy, bank_id).filter(KnownCopy.table_ref == table.table_ref).first())


def choose(db: Session, bank_id: Optional[UUID], table_ref: str, columns: List[str], hashed: List[str]) -> Plan:
    """Check a choice. The person key is always added when it can be. Raises Refused. Switching it off is always possible: it
    is the way out when something was set up since that encrypted columns do not go with."""
    if not any(c.strip() for c in [*columns, *hashed]):
        return Plan([], [], [])
    table = survey(db, bank_id).get(table_ref)
    if table is None or not table.person_key:
        raise Refused("Set the person key of this table first. It decides whose key a row is encrypted with")
    person, wanted = table.person_key, {c.strip().lower(): c.strip() for c in columns if c.strip()}
    if "." in person or any("." in c for c in wanted):
        raise Refused("A field inside another one cannot be encrypted, and neither can a table be with such a person key")
    if table.parent or any(children_of(table_ref, f.steps) for f in table.feeds):
        raise Refused(NO_CHILD)
    if any(f.outbox == privacy_events.SOURCE for f in table.feeds):
        raise Refused(NO_OUTBOX)
    if POSTGRES in table.engines.values():
        raise Refused(NO_POSTGRES)
    if not table.feeds:
        raise Refused("No connection writes this table, so nothing would be encrypted")
    if table.problem:
        raise Refused(f"People cannot be erased from this table: {table.problem}")
    keys = {k.lower() for f in table.feeds for k in f.primary_keys}
    types, loaded, notes = _types(db, table), _was_loaded(db, bank_id, table), []
    if "binary" in types.get(person.lower(), ()):
        raise Refused("The person key holds bytes. Their key could not be found again when somebody is erased")
    if wanted and person.lower() not in keys:
        wanted.setdefault(person.lower(), person)
    elif wanted:
        notes.append(f"{person} is the key of the table and stays readable, also in backups")
    hashes = {c.strip().lower(): c.strip() for c in hashed if c.strip()}
    if person.lower() in wanted:
        hashes.setdefault(person.lower(), person)
    for name in wanted:
        if name in keys:
            raise Refused(f"{name} is part of the table's key. Its rows could not be found again")
        if types and name not in types:
            raise Refused(f"The table has no column {name}")
        if loaded and types.get(name, {_TEXT}) != {_TEXT}:
            raise Refused(f"{name} is not text, and the type of a column cannot change in a table that was already loaded. Choose this before the first load, "
                          "or load into a new table")
        if hash_column(name) in types:
            raise Refused(f"The table has a column {hash_column(name)} of its own, so the hash of {name} has no place")
    extra = set(hashes) - set(wanted)
    if extra:
        raise Refused(f"A hash is only kept beside an encrypted column: {', '.join(sorted(extra))}")
    if wanted and loaded:
        notes.append("Rows that are there already stay in clear until the table is loaded again")
    return Plan(sorted(wanted.values(), key=str.lower), sorted(hashes.values(), key=str.lower), notes)


# ── What is set up after the choice ─────────────────────────────────────────
def _encrypted(db: Session, bank_id: Optional[UUID]) -> Set[str]:
    return {ref.lower() for ref, rule in _any(db, bank_id).items() if plan_of(rule)}


def require(db: Session, connection: Connection, only: Optional[Stream] = None) -> None:
    """Call before the commit that saves or starts a connection or one of its tables: refuses what would write encrypted
    columns in clear. The writers stop at the same things, for what does not come through here."""
    db.flush()
    refs = _encrypted(db, connection.bank_id)
    if not refs:
        return
    dest = db.get(Destination, connection.destination_id)
    streams = [only] if only is not None else db.query(Stream).filter(Stream.connection_id == connection.connection_id).all()
    for stream in streams:
        if not stream.is_enabled:
            continue
        ref = stream_target(stream, dest)
        children = [name for name, _ in children_of(ref, steps_of(stream))]
        table, why = next(((t, w) for t, w, wrong in (
            (ref, NO_POSTGRES, ref in refs and engine_of(dest) == POSTGRES), (ref, NO_CHILD, ref in refs and bool(children)),
            *((c, NO_CHILD, c in refs) for c in children)) if wrong), (None, None))
        if table:
            raise HTTPException(status.HTTP_409_CONFLICT, detail=f"Columns of {table} are stored encrypted. {why}.")


def require_route(db: Session, routes: Iterable[Tuple[Connection, Stream, Destination]], old_format: bool) -> None:
    """Before a worker learns where events go: it gets an error, holds them and tries again. Workers of event format 1 write by
    themselves and never ask what to encrypt, and an outbox may have been switched on after its columns were chosen."""
    routes = list(routes)
    refs: Dict[Optional[UUID], Set[str]] = {}
    outboxes = privacy_events.of(db, [stream.stream_id for _, stream, _ in routes])
    for conn, stream, dest in routes:
        if conn.bank_id not in refs:
            refs[conn.bank_id] = _encrypted(db, conn.bank_id)
        if stream_target(stream, dest) not in refs[conn.bank_id]:
            continue
        if stream.stream_id in outboxes and outboxes[stream.stream_id].on:
            raise HTTPException(status.HTTP_409_CONFLICT, detail=f"Columns of {stream_target(stream, dest)} are stored encrypted. {NO_OUTBOX}.")
        if old_format:
            raise HTTPException(status.HTTP_409_CONFLICT, detail=(
                "Columns of this table are stored encrypted, which event format 1 does not know. Set CDC_EVENT_FORMAT=2 on the workers."))


def save(rule: TableRule, plan: Plan) -> None:
    before = rule.sealed or {}
    was = {c.lower(): c for c in [*(before.get("was") or []), *(before.get("columns") or []), *plan.columns]}
    was_hashed = {c.lower(): c for c in [*(before.get("was_hashed") or []), *(before.get("hashed") or []), *plan.hashed]}
    rule.sealed = {"columns": plan.columns, "hashed": plan.hashed, "ever": True, "was": sorted(was.values()), "was_hashed": sorted(was_hashed.values())} \
        if plan.columns or before.get("ever") else {}


def refuse_person_key(db: Session, table_ref: str, person_key: Optional[str], bank_id: Optional[UUID]) -> None:
    rule = _any(db, bank_id).get(table_ref)
    if rule and (rule["person"] or "").lower() != (person_key or "").strip().lower():
        raise Refused("Columns of this table are or were encrypted with the keys of the people in its person key, so the person key cannot change")




def for_certificate(plan: Dict[str, Any]) -> Dict[str, Any]:
    facts = plan.get("keys")
    if not facts:
        return {"destroyed": 0, "statement": "No table of this customer stores columns encrypted with a key per person. What stands in backups can be read "
                                             "until the backup is deleted."}
    if facts["kept_because_of"]:
        return {**facts, "statement": "The key of this person was kept, because a legal hold needs their rows in a table with encrypted columns."}
    return {**facts, "statement": (
        "The keys of this person were destroyed. Encrypted values of the person can no longer be read anywhere, also not in backups and copies of these tables. "
        "Exceptions: a backup of this product's own database from before still holds the key, protected by the customer's key or the one of this installation, until that "
        "backup is deleted; and rows from before the option was switched on, columns that were not chosen, row keys and the hash beside a column are not encrypted.")}
