"""Walks from a column to where it comes from and to where it goes, also through several connections."""
from __future__ import annotations

from collections import defaultdict
from dataclasses import dataclass, field
from typing import Any, Dict, List, NamedTuple, Optional, Set, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import ColumnTag
from app.services.platform.access_tables import LIMITED, mine
from app.services.platform.lineage_places import Dataset
from app.services.platform.lineage_sql import HASHED, SAME
from app.services.platform.lineage_steps import HIDES

Node = Tuple[str, str]  # key of the dataset, column in lower case
MOST = 500


class Edge(NamedTuple):
    start: Node
    end: Node
    how: str
    sure: bool
    connection: str
    steps: Tuple[str, ...]


@dataclass
class Graph:
    names: Dict[Node, Dict[str, Any]] = field(default_factory=dict)
    down: Dict[Node, List[Edge]] = field(default_factory=lambda: defaultdict(list))
    up: Dict[Node, List[Edge]] = field(default_factory=lambda: defaultdict(list))


def tags(db: Session, bank_id: Optional[UUID]) -> Dict[Tuple[str, str], Set[str]]:
    out: Dict[Tuple[str, str], Set[str]] = defaultdict(set)
    for t in mine(db.query(ColumnTag), ColumnTag, bank_id):
        out[t.table_ref, t.column_name.lower()].add(t.tag)
    return dict(out)


def build(tables: List[Dict[str, Any]], tagged: Dict[Tuple[str, str], Set[str]]) -> Graph:
    g = Graph()
    for item in tables:
        body = item["body"]
        source = body["source"]
        start = Dataset(source["namespace"], source["dataset"]).key
        for c in source["columns"]:
            g.names.setdefault((start, c["name"].lower()), {
                "namespace": source["namespace"], "dataset": source["dataset"], "table": source["table"], "system": source["name"],
                "column": c["name"], "type": c["type"], "tags": [], "stream_id": None})
        for target in body["targets"]:
            end = Dataset(target["namespace"], target["dataset"]).key
            for c in target["columns"]:
                node = (end, c["name"].lower())
                g.names[node] = {
                    "namespace": target["namespace"], "dataset": target["dataset"], "table": target["table_ref"], "system": body["destination"]["name"],
                    "column": c["name"], "type": c["type"], "tags": sorted(tagged.get((target["table_ref"], c["name"].lower()), ())),
                    "stream_id": str(item["stream_id"]), "sure": c["sure"], "why": c.get("why", "")}
                words = tuple(_words(body["steps"][n - 1], n) for n in c["steps"] if n <= len(body["steps"]))
                for origin in c["from"]:
                    edge = Edge((start, origin["column"].lower()), node, origin["how"], c["sure"], body["connection"]["name"], words)
                    g.names.setdefault(edge.start, {"namespace": source["namespace"], "dataset": source["dataset"], "table": source["table"],
                                                    "system": source["name"], "column": origin["column"], "type": None, "tags": [], "stream_id": None})
                    g.down[edge.start].append(edge)
                    g.up[node].append(edge)
    return g


def _words(step: Dict[str, Any], number: int) -> str:
    detail = step.get("strategy") or step.get("operation") or step.get("op") or step.get("to_type")
    return f"{number}. {step['type']}{f' ({detail})' if detail else ''}"


def find(g: Graph, text: str, limit: int = 50) -> List[Dict[str, Any]]:
    """Columns whose name or table holds the text; the closest names first."""
    text = text.strip().lower()
    table, dot, column = text.rpartition(".")
    hits = []
    for node, info in g.names.items():
        name, home = node[1], info["table"].lower()
        if text in name:
            rank = 0 if name == text else 1 if name.startswith(text) else 2
        elif dot and column in name and table in home:
            rank = 0 if name == column else 1
        elif text in home:
            rank = 3
        else:
            continue
        hits.append((rank, home, name, info))
    return [info for *_, info in sorted(hits, key=lambda h: h[:3])[:limit]]


def trace(g: Graph, node: Node) -> Dict[str, Any]:
    """Everything before and after one column. ``how`` of an edge is what happens on that edge alone."""
    return {"column": g.names.get(node), "upstream": _walk(g, node, g.up, 0), "downstream": _walk(g, node, g.down, 1)}


def _walk(g: Graph, node: Node, edges: Dict[Node, List[Edge]], next_: int) -> Dict[str, Any]:
    out, seen, level, depth = [], {node}, [node], 0
    while level and len(out) < MOST:
        depth, following = depth + 1, []
        for at in level:
            for e in edges.get(at, ()):
                out.append({"depth": depth, "from": g.names[e.start], "to": g.names[e.end], "how": e.how, "sure": e.sure,
                            "connection": e.connection, "steps": list(e.steps)})
                if e[next_] not in seen:
                    seen.add(e[next_])
                    following.append(e[next_])
        level = following
    return {"edges": out[:MOST], "complete": len(out) <= MOST and not level}


class Untagged(NamedTuple):
    table_ref: str
    column: str
    comes_from: str  # the tagged column: table.column
    tags: List[str]
    how: str


def untagged(tables: List[Dict[str, Any]], tagged: Dict[Tuple[str, str], Set[str]]) -> List[Untagged]:
    """Columns without any tag that hold what a tagged column holds. A tag counts for the column as it is
    sent, so a tag on ``email`` counts for every column that the steps make from it."""
    sent: Dict[Node, Tuple[str, Set[str]]] = {}  # source column: the table and tag that say what it is
    made: Dict[Node, List[Tuple[Dict[str, Any], Node]]] = defaultdict(list)
    columns: Dict[Node, Tuple[str, str]] = {}
    for item in tables:
        body = item["body"]
        start = Dataset(body["source"]["namespace"], body["source"]["dataset"]).key
        for target in body["targets"]:
            end = Dataset(target["namespace"], target["dataset"]).key
            for c in body["source"]["columns"]:
                found = tagged.get((target["table_ref"], c["sent_as"].lower()), set()) & set(LIMITED)
                if found:
                    sent[start, c["name"].lower()] = (f"{target['table_ref']}.{c['sent_as']}", found)
            for c in target["columns"]:
                node = (end, c["name"].lower())
                columns[node] = (target["table_ref"], c["name"])
                made[node] += [(o, (start, o["column"].lower())) for o in c["from"]]

    known: Dict[Node, Optional[Tuple[str, Set[str], str]]] = {}

    def source(node: Node) -> Optional[Tuple[str, Set[str], str]]:
        if node in sent:
            return (*sent[node], SAME)
        return held(node) if node in columns else None

    def held(node: Node) -> Optional[Tuple[str, Set[str], str]]:
        """What a column at a destination holds: its own tags count first."""
        if node in known:
            return known[node]
        known[node] = None  # a circle of connections ends here
        ref, name = columns[node]
        own = tagged.get((ref, name.lower()))
        if own is not None:
            limited = own & set(LIMITED)
            known[node] = (f"{ref}.{name}", limited, SAME) if limited else None
            return known[node]
        best = None
        for origin, start in made[node]:
            if (found := source(start)) is not None:
                how = max(found[2], origin["how"], key=HIDES.__getitem__)
                if best is None or HIDES[how] < HIDES[best[2]]:
                    best = (found[0], found[1], how)
        known[node] = best
        return best

    out = []
    for node, (ref, name) in columns.items():
        if (ref, name.lower()) not in tagged and (found := held(node)) is not None:
            out.append(Untagged(ref, name, found[0], sorted(found[1]), found[2]))
    # Two connections may fill the same table: one line for each column.
    return sorted({(u.table_ref, u.column): u for u in out}.values(), key=lambda u: (u.table_ref, u.column))


def severity(found: List[Untagged]) -> str:
    return "low" if all(u.how == HASHED for u in found) else "medium"
