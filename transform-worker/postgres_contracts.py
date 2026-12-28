"""Data contracts for PostgreSQL destinations.

The same as platform-go/internal/connect/contracts_list.go and contracts_rules.go: rows that break a
contract are counted, set aside, or hold the connection until a person decided. The rows are judged
as they came, before the transform steps. tests/contract_cases.json holds the shared cases.
"""
from __future__ import annotations

import logging
import re
import time
from collections import Counter
from decimal import Decimal, InvalidOperation
from typing import Any, Dict, Iterable, List, Optional, Tuple

log = logging.getLogger("transform-worker.postgres-contracts")

EVERY = 30.0  # seconds between two looks and reports
WAIT = 5.0  # while a table waits for a person
SCHEMA = "schema"


class Held(Exception):
    """A contract says that these changes have to wait for a person."""


def number_text(text: str) -> str:
    """7, 7.0 and 7e0 are the same number."""
    if not any(c in text for c in ".eE"):
        return text
    try:
        plain = format(Decimal(text), "f")
    except InvalidOperation:
        return text
    return plain.rstrip("0").rstrip(".") if "." in plain else plain


def _text(value: Any, number: bool) -> Optional[str]:
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (int, float)):
        return number_text(repr(value))
    if isinstance(value, str):
        return number_text(value) if number else value
    return None  # a list or an object: never one of the allowed values


_MIDNIGHT = re.compile(r"(\d{4}-\d\d-\d\d)[T ]00:00:00(\.0+)?(Z|\+00:00)?")


def _banned(text: Optional[str], values: frozenset) -> bool:
    """A forbidden day covers every way the start of that day is written."""
    if text is None:
        return False
    day = _MIDNIGHT.fullmatch(text)
    return text in values or bool(day and day.group(1) in values)


class Rules:
    def __init__(self, specs: List[dict]):
        self.specs = specs
        self._checks = [(i, s["column"], None if s["check"] == "required" else frozenset(s["values"]), bool(s.get("number")), s["check"] == "forbidden")
                        for i, s in enumerate(specs)]

    def broken(self, row: dict) -> List[int]:
        out = []
        for i, column, values, number, forbidden in self._checks:
            value = row.get(column)
            if values is None:
                if value is None:
                    out.append(i)
            elif forbidden:
                if value is not None and _banned(_text(value, number), values):
                    out.append(i)
            elif value is not None and not (type(value) is str and not number and value in values) and _text(value, number) not in values:
                out.append(i)
        return out

    def why(self, i: int) -> str:
        """Kept with a row that is set aside. Never the value."""
        s = self.specs[i]
        said = {"required": "is empty", "forbidden": "has a value that the contract rules out"}.get(s["check"], "has a value that is not allowed")
        return f"its data contract does not allow it: {s['column']} {said}"


class Contracts:
    """The contracts of one connection."""

    def __init__(self, cp, connection_id: str):
        self.cp, self.id = cp, connection_id
        self._tables: Optional[Dict[str, dict]] = None
        self._digest = ""
        self._looked = 0.0
        self._counts: Dict[Tuple[str, int], Counter] = {}
        self._now: List[Tuple[dict, int, Counter]] = []
        self._waiting: List[dict] = []

    def _load(self) -> None:
        found = self.cp.get(f"/contracts/{self.id}")
        for table in found["tables"].values():
            table["checks"] = Rules(table["rules"])
        self._tables, self._digest, self._looked = found["tables"], found["digest"], time.monotonic()

    def look(self) -> None:
        """Called all the time. Without a first list nothing may be written; later the last one stays when nobody answers."""
        if self._tables is None:
            try:
                self._load()
            except Exception as exc:
                raise RuntimeError(f"the data contracts cannot be loaded ({type(exc).__name__})") from exc
        elif time.monotonic() - self._looked >= (WAIT if self._waiting else EVERY):
            try:
                self._load()
                self.report()
            except Exception as exc:
                self._looked = time.monotonic()
                log.warning("connection %s: data contracts: the control plane does not answer (%s)", self.id, type(exc).__name__)

    def check(self, messages: Iterable[Tuple[dict, str]]) -> Dict[int, str]:
        """Why events have to be set aside, by ``id(event)``. Raises Held when the batch has to wait."""
        if self._tables is None:
            self.look()
        aside: Dict[int, str] = {}
        held: Counter = Counter()
        self._now = []
        for message, _ in messages:
            if not self._tables or message["type"] != "cdc_transform":
                continue
            name = f"{message['dest_schema']}.{message['dest_table']}".lower()
            if name not in self._tables:
                continue
            if not self._agreed(name, message.get("schema_id")):
                held[self._tables[name]["contract_id"], SCHEMA] += len(message["events"])
            table = self._tables.get(name)
            if table is None:
                continue
            rows, broken, rules = 0, Counter(), table["checks"]
            for event in message["events"] if rules.specs else ():
                if event["op"] == "DELETE":
                    continue
                rows += 1
                for i in rules.broken(event["after"]):
                    spec = rules.specs[i]
                    broken[spec["id"]] += 1
                    if spec["action"] == "hold":
                        held[table["contract_id"], spec["id"]] += 1
                    elif spec["action"] == "aside":
                        aside.setdefault(id(event), rules.why(i))
            self._now.append((table, rows, broken))
        waiting = [{"contract_id": c, "rule_id": r, "rows": n} for (c, r), n in sorted(held.items())]
        if waiting != self._waiting:
            before, self._waiting = self._waiting, waiting
            if waiting:
                log.warning("connection %s: writing waits for a decision about a data contract", self.id)
            try:
                self.report()
            except Exception as exc:
                log.warning("connection %s: data contracts: the control plane does not answer (%s)", self.id, type(exc).__name__)
                self._waiting = before if waiting else []
        if waiting:
            raise Held
        return aside

    def _agreed(self, name: str, schema_id: Any) -> bool:
        key = str(schema_id)
        known = self._tables[name].get("schemas")
        if known is None or key in known:
            return known is None or known[key]
        self._load()  # the columns are newer than the list
        known = self._tables.get(name, {}).get("schemas")
        if known is not None and key not in known:
            raise RuntimeError(f"the control plane does not know the columns {key} of {name}, so its data contract cannot be checked")
        return known is None or known[key]

    def written(self) -> None:
        """The batch that was checked last is in the destination."""
        for table, rows, broken in self._now:
            count = self._counts.setdefault((table["contract_id"], table["number"]), Counter())
            count[""] += rows
            count.update(broken)
        self._now = []

    def report(self) -> None:
        """Names of rules and numbers of rows. What could not be sent is sent next time."""
        if not self._tables and not self._counts:
            return
        checked = [{"contract_id": c, "number": n, "rows": count[""], "broken": {r: k for r, k in count.items() if r}} for (c, n), count in self._counts.items()]
        self.cp.post(f"/contracts/{self.id}/report", {"digest": self._digest, "checked": checked, "waiting": self._waiting})
        self._counts = {}
