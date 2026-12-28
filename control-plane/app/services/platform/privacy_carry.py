"""What an entry of the "do not load again" list was made for, so that a change of names does not empty the list.

An entry keeps the column of the table that the person was erased by, and where that column came from: source, table
and field. A table that is filled from the same place under another name gets the same entries (``carry``). Where it is
not certain which field of a source row holds the person, the field is None: every writer stops on that, and the reason
is shown. Only a release by two people takes an entry off.
"""
from __future__ import annotations

from typing import Any, Dict, Iterable, List, Mapping, NamedTuple, Optional, Tuple
from uuid import UUID

from sqlalchemy import func, or_, text
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session, aliased

from app.models.connection import Connection
from app.models.platform import NO_BANK, SuppressedPerson, TableRule
from app.models.source_destination import Source
from app.services.platform import capture_columns, evidence
from app.services.platform.privacy import now, owned
from app.services.platform.privacy_tables import Feed, LakeTable, source_field, survey

SAME_ENTRY = [text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"), "connection_id", "table_ref", "person_hash"]


class Refused(Exception):
    """The text is safe to show."""


class Field(NamedTuple):
    name: Optional[str]  # where a source row holds the person
    reason: Optional[str] = None  # why that is not certain


def _place(source: Optional[Source]) -> str:
    return f"{source.host}:{source.port}/{source.database_name}".lower() if source else ""


def _split(field: str) -> Tuple[str, str]:
    """A column, and the path inside it."""
    head, dot, rest = field.partition(".")
    return head, dot + rest


class _Sources:
    """Sources and column choices of feeds, each read once."""

    def __init__(self, db: Session, feeds: Iterable[Feed]):
        feeds = list(feeds)
        self.places = {s.source_id: _place(s) for s in db.query(Source).filter(Source.source_id.in_({f.source_id for f in feeds}))} if feeds else {}
        self.chosen = capture_columns.applied(db, [f.stream_id for f in feeds]) if feeds else {}

    def origin(self, feed: Feed, field: str) -> Dict[str, str]:
        head, rest = _split(field)
        return {"source_id": str(feed.source_id), "place": self.places.get(feed.source_id, ""), "schema": feed.source_schema,
                "table": feed.source_table, "field": (capture_columns.source_of(self.chosen.get(feed.stream_id), head) or head) + rest}

    def same(self, feed: Feed, sources: List[Dict[str, str]]) -> Optional[Dict[str, str]]:
        return next((s for s in sources if (s["schema"], s["table"]) == (feed.source_schema, feed.source_table) and (
            s["source_id"] == str(feed.source_id) or s["place"] and s["place"] == self.places.get(feed.source_id))), None)

    def name_of(self, feed: Feed, field: str) -> Optional[str]:
        """How the rows of this feed call a field of the source. None: it is not copied."""
        row = self.chosen.get(feed.stream_id)
        if row is None:
            return field
        choice, (head, rest) = capture_columns.Choice(row.columns, row.renames), _split(field)
        return choice.name_of(head) + rest if choice.copies(head) else None

    def field(self, table: LakeTable, feed: Feed, column: Optional[str], sources: List[Dict[str, str]]) -> Field:
        by_rule = table.covered and (column is None or column.lower() == (table.person_key or "").lower())
        own, came_from = feed.person_field if by_rule else None, self.same(feed, sources)
        if came_from:
            name = self.name_of(feed, came_from["field"])
            if name is None:
                return Field(None, f"People were erased by the source column {came_from['field']}, which is not copied any more")
            if own and own.lower() != name.lower():
                return Field(None, f"People were erased by the source column {came_from['field']}, but the person key is made from {own} now")
            return Field(name)
        if own:
            return Field(own)
        name = source_field(column, feed.steps) if column else None
        return Field(name) if name else Field(None, table.problem or f"People were erased by {column}, which a transform step changes now")


def _live(db: Session, bank_id: Optional[UUID]):
    return owned(db.query(SuppressedPerson), SuppressedPerson, bank_id).filter(SuppressedPerson.released_at.is_(None))


def made_for(db: Session, bank_id: Optional[UUID], tables: Iterable[LakeTable]) -> Dict[str, Dict[str, Any]]:
    """What to keep with new entries of these tables."""
    known, wanted = survey(db, bank_id), list(tables)
    read = _Sources(db, [f for t in known.values() for f in t.feeds])
    fed = {}
    for ref, t in known.items():
        for f in t.feeds:
            for key in {str(f.source_id), read.places.get(f.source_id)}:
                fed.setdefault((key, f.source_schema, f.source_table), set()).add(ref)
    out = {}
    for t in wanted:
        sources, beside = [], set()
        for f in t.feeds:
            if f.person_field and (origin := read.origin(f, f.person_field)) not in sources:
                sources.append(origin)
            for key in (str(f.source_id), read.places.get(f.source_id)):
                beside |= fed.get((key, f.source_schema, f.source_table), set())
        out[t.table_ref] = {"person_column": t.person_key, "sources": sources, "left_alone": sorted(beside - {t.table_ref})}
    return out


def _complete(db: Session, bank_id: Optional[UUID], tables: Mapping[str, LakeTable]) -> None:
    """Entries from before this was kept, or made while nothing wrote the table, get it from what is there now."""
    lacking = _live(db, bank_id).filter(SuppressedPerson.sources == text("'[]'::jsonb"), SuppressedPerson.table_ref.in_(tables))
    refs = [r for (r,) in lacking.with_entities(SuppressedPerson.table_ref).distinct()]
    if not refs:
        return
    for ref, facts in made_for(db, bank_id, [tables[r] for r in refs if tables[r].covered]).items():
        if facts["sources"]:
            lacking.filter(SuppressedPerson.table_ref == ref, func.lower(func.coalesce(SuppressedPerson.person_column, facts["person_column"]))
                           == facts["person_column"].lower()).update(facts, synchronize_session=False)


def carry(db: Session, conn: Connection, tables: Mapping[str, LakeTable]) -> int:
    """Entries for tables that this connection fills from a place that people were erased from under another name."""
    feeds = {ref: next(f for f in t.feeds if f.connection_id == conn.connection_id) for ref, t in tables.items()}
    _complete(db, conn.bank_id, tables)
    read, carried = _Sources(db, feeds.values()), 0
    still_filled = {ref for ref, t in survey(db, conn.bank_id).items() if t.feeds}
    for ref, feed in feeds.items():
        here, there = {"schema": feed.source_schema, "table": feed.source_table}, aliased(SuppressedPerson)
        places = [{**here, "source_id": str(feed.source_id)}]
        if read.places.get(feed.source_id):
            places.append({**here, "place": read.places[feed.source_id]})
        has = (owned(db.query(there.suppressed_person_id), there, conn.bank_id)
               .filter(there.table_ref == ref, there.person_hash == SuppressedPerson.person_hash,
                       or_(there.released_at.is_(None), there.erasure_request_id.is_not_distinct_from(SuppressedPerson.erasure_request_id))))
        lacking = (_live(db, conn.bank_id).filter(
            SuppressedPerson.table_ref != ref, or_(*(SuppressedPerson.sources.contains([p]) for p in places)),
            ~SuppressedPerson.left_alone.has_key(ref), ~has.exists()).all())
        # One entry for each person. Of several, the one by this table's own person key, then of a table that lost its name.
        own = feed.person_field and read.origin(feed, feed.person_field)["field"]
        best: Dict[str, Tuple[Any, SuppressedPerson, str]] = {}
        for row in lacking:
            field = read.same(feed, row.sources)["field"]
            rank = (field == own, row.table_ref not in still_filled, field, row.table_ref)
            if row.person_hash not in best or best[row.person_hash][0] < rank:
                best[row.person_hash] = (rank, row, field)
        came_from: Dict[str, int] = {}
        for _, row, field in best.values():
            facts = dict(person_column=tables[ref].person_key if field == own else read.name_of(feed, field) or field,
                         sources=[read.origin(feed, field) | {"field": field}, *(s for s in row.sources if s["field"] == field)],
                         left_alone=row.left_alone, carried_from=row.table_ref, erasure_request_id=row.erasure_request_id)
            db.execute(insert(SuppressedPerson).values(
                bank_id=conn.bank_id, connection_id=conn.connection_id, table_ref=ref, person_hash=row.person_hash, created_by=row.created_by, **facts,
            ).on_conflict_do_update(index_elements=SAME_ENTRY, set_={
                **facts, "released_by": None, "released_at": None, "release_requested_by": None, "release_requested_at": None, "updated_at": now()}))
            came_from[row.table_ref] = came_from.get(row.table_ref, 0) + 1
        for old, people in sorted(came_from.items()):
            evidence.append(db, bank_id=conn.bank_id, actor="service:privacy", kind="erasure", subject=ref,
                            body={"action": "kept_out_here_too", "from_table": old, "people": people, "connection_id": str(conn.connection_id)})
        carried += len(best)
    return carried


def fields(db: Session, bank_id: Optional[UUID], tables: Mapping[str, LakeTable], connection_id: Optional[UUID] = None) -> Dict[str, Field]:
    """Where the source rows hold the people of each table's list. Of one connection, or of all of them."""
    feeds = {ref: [f for f in t.feeds if connection_id in (None, f.connection_id)] for ref, t in tables.items()}
    read = _Sources(db, [f for of_table in feeds.values() for f in of_table])
    rows = _live(db, bank_id).with_entities(SuppressedPerson.table_ref, SuppressedPerson.person_column, SuppressedPerson.sources).distinct()
    found: Dict[str, List[Field]] = {}
    for ref, column, sources in rows.filter(SuppressedPerson.table_ref.in_(feeds)):
        found.setdefault(ref, []).extend(read.field(tables[ref], f, column, sources) for f in feeds[ref])
    if connection_id:  # rows that were read before a rename still go to the old name
        everywhere = [f for of_table in feeds.values() for f in of_table]
        for ref, column, sources in rows.filter(SuppressedPerson.connection_id == connection_id, SuppressedPerson.table_ref.notin_(feeds)):
            for feed in everywhere:
                if came_from := read.same(feed, sources):
                    found.setdefault(ref, []).append(Field(read.name_of(feed, came_from["field"]) or came_from["field"]))
    out = {}
    for ref, several in found.items():
        lost = next((f for f in several if f.name is None), None)
        # Two connections may call the field differently. In one connection there is one field for a table.
        if lost is None and connection_id and len({f.name.lower() for f in several}) > 1:
            lost = Field(None, "People were erased from this table by different columns, so nobody can be kept out reliably")
        if several:
            out[ref] = lost or several[0]
    return out


def refuse_person_key(db: Session, table_ref: str, person_key: Optional[str], bank_id: Optional[UUID]) -> None:
    """The hashes in the list are of values of one column. Another person key would let everybody in again."""
    from app.services.platform import privacy_sealed  # it needs the tables, which need this file
    try:
        privacy_sealed.refuse_person_key(db, table_ref, person_key, bank_id)
    except privacy_sealed.Refused as exc:
        raise Refused(str(exc)) from None
    rule = owned(db.query(TableRule.person_key), TableRule, bank_id).filter(TableRule.table_ref == table_ref).scalar()
    column = func.coalesce(SuppressedPerson.person_column, rule)
    other = (_live(db, bank_id).with_entities(column).filter(
        SuppressedPerson.table_ref == table_ref, column.isnot(None), func.lower(column) != (person_key or "").strip().lower()).first())
    if other:
        raise Refused(f"People were erased from this table by its column {other[0]} and are kept out by it, so the person key cannot "
                      "change. Two people can first let them in again on the privacy page, under Kept out.")
