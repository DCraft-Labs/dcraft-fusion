"""What we know about each lake table: columns, tags, region and where it is stored."""
from __future__ import annotations

from dataclasses import dataclass, field
from typing import Dict, List, Optional, Set
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import ColumnTag, LakeTableStat, TableRule
from app.services.platform import upkeep_copies, upkeep_destinations

LIMITED = ("personal", "sensitive", "financial")


def mine(query, model, bank_id: Optional[UUID]):
    return query.filter(model.bank_id.is_(None) if bank_id is None else model.bank_id == bank_id)


@dataclass
class TableFacts:
    region: Optional[str] = None
    tags: Dict[str, Set[str]] = field(default_factory=dict)
    measured: Set[str] = field(default_factory=set)  # columns seen in the table itself

    @property
    def columns(self) -> Optional[List[str]]:
        """Every column, or None while nobody has measured the table."""
        return sorted(self.measured | self.tags.keys()) if self.measured else None

    @property
    def unchecked(self) -> Optional[int]:
        return len(self.measured - self.tags.keys()) if self.measured else None

    def tagged(self, tag: str) -> List[str]:
        return sorted(c for c, tags in self.tags.items() if tag in tags)

    def add(self, table: "TableFacts") -> None:
        """This is a copy of that table's rows, so what protects them there does so here."""
        self.region = self.region or table.region
        for column, tags in table.tags.items():
            self.tags.setdefault(column, set()).update(tags)

    def limited(self, column: str) -> bool:
        """Tagged as something to protect, or never checked."""
        tags = self.tags.get(column)
        return not tags or bool(tags.intersection(LIMITED))


def load(db: Session, bank_id: Optional[UUID]) -> Dict[str, TableFacts]:
    out = {ref: TableFacts() for ref in upkeep_destinations.lake_tables(db, bank_id)}
    for rule in mine(db.query(TableRule), TableRule, bank_id):
        out.setdefault(rule.table_ref, TableFacts()).region = rule.region
    for tag in mine(db.query(ColumnTag), ColumnTag, bank_id):
        out.setdefault(tag.table_ref, TableFacts()).tags.setdefault(tag.column_name.lower(), set()).add(tag.tag)
    for stat in mine(db.query(LakeTableStat), LakeTableStat, bank_id):
        out.setdefault(stat.table_ref, TableFacts()).measured.update(c.lower() for c in stat.column_bytes or {})
    upkeep_copies.inherit(db, bank_id, out, TableFacts.add, TableFacts)
    return dict(sorted(out.items()))
