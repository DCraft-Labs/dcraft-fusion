"""Which tables hold people, in the lake and in every other destination, which connections write them, and
which cannot be covered."""
from __future__ import annotations

from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field, replace
from typing import Any, Callable, Dict, Iterator, List, Optional, Set, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app import connectors
from app.models.connection import Connection, Stream
from app.models.platform import ColumnTag, LakeTableStat, TableRule
from app.models.source_destination import Destination
from app.services.platform import connect_settings, privacy_events, upkeep_copies
from app.services.platform.privacy import owned
from app.services.platform.privacy_models import KnownCopy

LAKE, POSTGRES = "iceberg", "postgres"

# Steps that only change what the person hash ignores: outer spaces and upper or lower case.
_HARMLESS_STRING_OPS = {"trim", "ltrim", "rtrim", "lower", "upper"}
_TEXT_TYPES = {"string", "str", "text", "varchar"}


@dataclass
class Feed:
    """One connection that writes the table."""

    connection_id: UUID
    destination_id: UUID
    active: bool
    source_schema: str
    source_table: str
    primary_keys: List[str]
    steps: List[Dict[str, Any]]
    person_field: Optional[str] = None  # where the source row holds the person
    source_id: Optional[UUID] = None
    stream_id: Optional[UUID] = None
    outbox: Optional[str] = None  # privacy_events.SOURCE or EVENTS


@dataclass
class OldCopy:
    """A copy that nothing writes any more. ``reason``: why nobody can be erased from it."""

    known_copy_id: UUID
    destination_id: UUID
    destination: str
    seen_at: Any
    reason: Optional[str] = None


@dataclass
class LakeTable:
    table_ref: str
    person_key: Optional[str] = None
    destination_ids: List[UUID] = field(default_factory=list)
    engines: Dict[UUID, Optional[str]] = field(default_factory=dict)  # of each destination
    feeds: List[Feed] = field(default_factory=list)
    old: List[OldCopy] = field(default_factory=list)
    parent: Optional[Tuple[str, str]] = None  # (parent table, parent key) of a flattened child table
    problem: Optional[str] = None

    def lake_feeds(self) -> List[Feed]:
        return [f for f in self.feeds if self.engines.get(f.destination_id) == LAKE]

    @property
    def covered(self) -> bool:
        return self.problem is None


def is_lake(dest: Destination) -> bool:
    kind = dest.connector_definition.connector_type if dest.connector_definition else ""
    return kind == "iceberg" or bool((dest.connection_config or {}).get("catalog_type"))


def engine_of(dest: Destination) -> Optional[str]:
    """How a person is erased there: "iceberg", "postgres" or the type of a connector. None: not at all."""
    if is_lake(dest):
        return LAKE
    kind = (dest.connector_definition.connector_type if dest.connector_definition else "").lower()
    if kind in ("postgres", "postgresql"):
        return POSTGRES
    found = connectors.find("destination", kind)
    if found and found.erases_people and connect_settings.of(dest.connection_config) is not None:
        return kind
    return None


def target_schema(stream: Stream, dest: Destination) -> str:
    """Same order as ``get_transform_route`` uses to choose the lake schema."""
    return stream.destination_schema_name or (dest.connection_config or {}).get("namespace") or "dw"


def stream_target(stream: Stream, dest: Destination) -> str:
    return f"{target_schema(stream, dest)}.{stream.destination_table_name or stream.source_table_name}".lower()


def steps_of(stream: Stream) -> List[Dict[str, Any]]:
    spec = stream.transform_overrides
    steps = spec.get("transforms") if isinstance(spec, dict) else None
    return [s for s in steps or [] if isinstance(s, dict)]


def keys_of(raw: Any) -> List[str]:
    if isinstance(raw, dict):
        raw = list(raw)
    if isinstance(raw, list):
        return [str(k) for k in raw]
    return [str(raw)] if raw else []


def children_of(ref: str, steps: List[Dict[str, Any]]) -> List[Tuple[str, Dict[str, Any]]]:
    """The tables that steps make from the table ``ref``, each with its step."""
    schema = ref.rsplit(".", 1)[0]
    return [(f"{schema}.{s.get('child_table') or str(s.get('column')) + '_items'}".lower(), s) for s in steps
            if s.get("type") in ("json_flatten_child", "flatten_child_table")]


def source_field(person_key: str, steps: List[Dict[str, Any]]) -> Optional[str]:
    """The source field the lake's person column comes from, or None if a step changes it."""
    want = person_key.lower()
    name = person_key
    for step in reversed(steps):
        kind = step.get("type")
        column = str(step.get("column") or "")
        if kind in ("json_flatten_child", "flatten_child_table"):
            continue
        if kind in ("json_flatten_inline", "flatten_inline"):
            renames = step.get("output_columns") or {}
            made = {str(renames.get(f, f"{column}_{f}")).lower() for f in (step.get("json_schema") or {})}
            if want in made:
                return None
            continue
        default = {"date_op": f"{column}_{step.get('operation') or 'year'}", "json_extract": f"{column}_extracted",
                   "expression": "expr_result"}.get(str(kind), column)
        if str(step.get("output_column") or default).lower() != want:
            continue
        op = step.get("op") or step.get("operation") or "trim"
        if kind == "string_op" and op in _HARMLESS_STRING_OPS:
            pass
        elif kind == "cast" and str(step.get("to_type") or "string").lower() in _TEXT_TYPES:
            pass
        else:
            return None
        name, want = column, column.lower()
    return name


_round: ContextVar[Optional[Dict[Any, Dict[str, "LakeTable"]]]] = ContextVar("privacy_survey", default=None)


@contextmanager
def one_survey() -> Iterator[None]:
    """Inside, the tables of a customer are read once. For a round of some seconds over many requests."""
    token = _round.set({})
    try:
        yield
    finally:
        _round.reset(token)


def survey(db: Session, bank_id: Optional[UUID]) -> Dict[str, LakeTable]:
    """Every table we know of, from streams, rules, tags and measurements."""
    known = _round.get()
    if known is None:
        return _survey(db, bank_id)
    if bank_id not in known:
        known[bank_id] = _survey(db, bank_id)
    return known[bank_id]


def _survey(db: Session, bank_id: Optional[UUID]) -> Dict[str, LakeTable]:
    tables: Dict[str, LakeTable] = {}

    def table(ref: str) -> LakeTable:
        return tables.setdefault(ref, LakeTable(ref))

    def place(t: LakeTable, destination_id: Optional[UUID]) -> None:
        if destination_id and destination_id not in t.destination_ids:
            t.destination_ids.append(destination_id)

    rows = (owned(db.query(Stream, Connection, Destination), Connection, bank_id)
            .join(Connection, Connection.connection_id == Stream.connection_id)
            .join(Destination, Destination.destination_id == Connection.destination_id)
            .filter(Connection.is_deleted.is_(False), Destination.is_deleted.is_(False),
                    Stream.is_enabled.is_(True)).all())
    outboxes = privacy_events.of(db, [stream.stream_id for stream, _, _ in rows])
    for stream, conn, dest in rows:
        ref, steps, outbox = stream_target(stream, dest), steps_of(stream), outboxes.get(stream.stream_id)
        feed = Feed(connection_id=conn.connection_id, destination_id=dest.destination_id, active=conn.status == "active",
                    source_schema=stream.source_schema_name or "", source_table=stream.source_table_name,
                    primary_keys=keys_of(stream.primary_keys) or ["id"], steps=steps, source_id=conn.source_id, stream_id=stream.stream_id)
        table(ref).feeds.append(feed)
        place(table(ref), dest.destination_id)
        if outbox and outbox.on:
            feed.outbox = privacy_events.SOURCE
            for name in outbox.tables:
                made = table(f"{target_schema(stream, dest)}.{name}".lower())
                made.feeds.append(replace(feed, source_table=privacy_events.source_name(stream.source_table_name, name), steps=[],
                                          outbox=privacy_events.EVENTS))
                place(made, dest.destination_id)
        for name, step in children_of(ref, steps):
            child = table(name)
            child.parent = (ref, str(step.get("parent_pk") or "id"))
            place(child, dest.destination_id)

    for model in (LakeTableStat, ColumnTag):
        for (ref,) in owned(db.query(model.table_ref).distinct(), model, bank_id):
            table(ref)
    rules = owned(db.query(TableRule), TableRule, bank_id).all()
    engines = {d.destination_id: engine_of(d) for d in owned(db.query(Destination), Destination, bank_id)
             .filter(Destination.is_deleted.is_(False))}
    for ref, destination_id in owned(db.query(LakeTableStat.table_ref, LakeTableStat.destination_id),
                                     LakeTableStat, bank_id):
        if destination_id in engines:
            place(tables[ref], destination_id)
    for rule in rules:
        t = table(rule.table_ref)
        t.person_key = (rule.person_key or "").strip() or None
        if rule.destination_id in engines:
            place(t, rule.destination_id)
    _old_copies(db, bank_id, tables, engines, place)
    for _, copy in upkeep_copies.copies(db, bank_id):
        tables.pop(copy, None)  # the jobs of the table itself also do its history (platform-go/internal/erase/copies.go)
    for t in tables.values():
        t.engines = {d: engines.get(d) for d in t.destination_ids}
        t.problem = _problem(t, tables)
    return tables


def _old_copies(db: Session, bank_id: Optional[UUID], tables: Dict[str, LakeTable], engines: Dict[UUID, Optional[str]],
                place: Callable[[LakeTable, Optional[UUID]], None]) -> None:
    """Copies of deleted connections, deleted destinations, old names and tables that are switched off."""
    rows = (owned(db.query(KnownCopy, Destination.destination_name), KnownCopy, bank_id)
            .outerjoin(Destination, Destination.destination_id == KnownCopy.destination_id).filter(KnownCopy.gone_at.is_(None)))
    for copy, name in rows:
        t = tables.setdefault(copy.table_ref, LakeTable(copy.table_ref))
        if any(f.destination_id == copy.destination_id for f in t.feeds):
            continue
        old = OldCopy(copy.known_copy_id, copy.destination_id, name or str(copy.destination_id), copy.seen_at)
        t.old.append(old)
        if copy.destination_id not in engines:
            old.reason = f"The destination {old.destination} was deleted here. The copy that was loaded into it is not reached"
        elif engines[copy.destination_id] is None:
            old.reason = f"Nobody can be erased from the type of the destination {old.destination}, which still has an old copy"
        else:
            place(t, copy.destination_id)


def gaps(tables: Dict[str, LakeTable]) -> List[Dict[str, Any]]:
    """What an erasure does not reach: whole tables, and old copies of tables."""
    out = []
    for ref, t in sorted(tables.items()):
        lost = [o for o in t.old if o.reason]
        if not t.covered and (t.destination_ids or t.feeds or not lost):
            out.append({"table_ref": ref, "reason": t.problem})
        out += [{"table_ref": ref, "reason": o.reason, "known_copy_id": str(o.known_copy_id)} for o in lost]
    return out


def _problem(t: LakeTable, tables: Dict[str, LakeTable]) -> Optional[str]:
    if not t.person_key:
        return "No person key is set for this table"
    if not t.destination_ids:
        return "No destination is known for this table. Set one in its table rule"
    if any(engine is None for engine in t.engines.values()):
        return "A destination of this table was deleted, or people cannot be erased from its type"
    if t.parent:
        ref, key = t.parent
        parent = tables.get(ref)
        if not (parent and parent.person_key and parent.person_key.lower() == key.lower()
                and t.person_key.lower() == f"parent_{key}".lower()):
            return (f"Rows are made from {ref}. They are kept out only when both tables use "
                    f"'{key}' as the person key")
    for feed in t.feeds:
        feed.person_field = source_field(t.person_key, feed.steps)
        if feed.person_field is None:
            return "A transform step changes the person key, so an erased person could not be recognised on reload"
    return None


def known_columns(db: Session, bank_id: Optional[UUID]) -> Tuple[Set[Tuple[str, str]], Set[Tuple[str, str]]]:
    """(all columns we know, columns a person has checked), as (table_ref, column)."""
    known: Set[Tuple[str, str]] = set()
    checked: Set[Tuple[str, str]] = set()
    for stat in owned(db.query(LakeTableStat), LakeTableStat, bank_id):
        known.update((stat.table_ref, c.lower()) for c in stat.column_bytes or {})
    for tag in owned(db.query(ColumnTag), ColumnTag, bank_id):
        known.add((tag.table_ref, tag.column_name.lower()))
        if tag.confirmed:
            checked.add((tag.table_ref, tag.column_name.lower()))
    return known, checked
