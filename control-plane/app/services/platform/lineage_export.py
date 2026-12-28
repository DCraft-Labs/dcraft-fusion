"""Lineage for other tools: OpenLineage events, and CSV for a spreadsheet."""
from __future__ import annotations

import csv
import io
import json
from datetime import datetime
from typing import Any, Dict, Iterator, List

from app.services.platform.access_log import _cell as cell
from app.services.platform.lineage_sql import CHANGED, HASHED, SAME
from app.services.platform.lineage_steps import PARTIAL

PRODUCER = "https://github.com/DCraft-Labs/fusion-cdc-engine"
EVENT = "https://openlineage.io/spec/2-0-2/OpenLineage.json#/$defs/JobEvent"
FACETS = {"schema": "https://openlineage.io/spec/facets/1-1-1/SchemaDatasetFacet.json",
          "columnLineage": "https://openlineage.io/spec/facets/1-2-0/ColumnLineageDatasetFacet.json",
          "ownership": "https://openlineage.io/spec/facets/1-0-0/OwnershipDatasetFacet.json"}
HOW = {SAME: "copied as it is", CHANGED: "changed by a transform step", PARTIAL: "partly hidden by a mask", HASHED: "replaced by a hash"}


def _facet(name: str, **values: Any) -> Dict[str, Any]:
    return {"_producer": PRODUCER, "_schemaURL": FACETS[name], **values}


def _fields(columns: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    return [{"name": c["name"], **({"type": c["type"]} if c.get("type") else {})} for c in columns]


def openlineage(tables: List[Dict[str, Any]], owners: Dict[str, Dict[str, Any]], at: datetime) -> Iterator[str]:
    """One JobEvent per copied table and line. A job without a run says how things are set up, not that it ran."""
    for item in tables:
        body, source = item["body"], item["body"]["source"]
        entry = {"namespace": source["namespace"], "name": source["dataset"]}
        outputs = []
        for t in body["targets"]:
            facets = {"schema": _facet("schema", fields=_fields(t["columns"])), "columnLineage": _facet("columnLineage", fields={
                c["name"]: {"inputFields": [{**entry, "field": o["column"], "transformations": [_transformation(o["how"], c)]} for o in c["from"]]}
                for c in t["columns"]})}
            if (owner := owners.get(t["table_ref"])) is not None:
                facets["ownership"] = _facet("ownership", owners=[{"name": owner["name"], "type": "MAINTAINER"}])
            outputs.append({"namespace": t["namespace"], "name": t["dataset"], "facets": facets})
        yield json.dumps({
            "eventTime": at.isoformat(), "producer": PRODUCER, "schemaURL": EVENT,
            "job": {"namespace": "fusion-cdc", "name": f"{body['connection']['id']}.{source['table']}", "facets": {}},
            "inputs": [{**entry, "facets": {"schema": _facet("schema", fields=_fields(source["columns"]))}}], "outputs": outputs,
        }, ensure_ascii=False) + "\n"


def _transformation(how: str, column: Dict[str, Any]) -> Dict[str, Any]:
    text = HOW[how] if column["sure"] else f"not sure: {column.get('why') or 'the step cannot be followed'}"
    return {"type": "DIRECT", "subtype": "IDENTITY" if how == SAME else "TRANSFORMATION", "description": text, "masking": how in (PARTIAL, HASHED)}


HEAD = ["connection", "source", "source_table", "source_column", "what_happens", "steps", "destination", "table", "column", "type", "sure", "why_not",
        "tags", "responsible"]


def as_csv(tables: List[Dict[str, Any]], tagged: Dict[Any, set], owners: Dict[str, Dict[str, Any]]) -> Iterator[str]:
    """One line for each source column of each column. A column that is made from nothing gets one line too."""
    out = io.StringIO()
    writer = csv.writer(out)
    writer.writerow(HEAD)
    for item in tables:
        body = item["body"]
        for t in body["targets"]:
            owner = (owners.get(t["table_ref"]) or {}).get("name", "")
            for c in t["columns"]:
                for o in c["from"] or [{"column": "", "how": None}]:
                    writer.writerow([cell(v) for v in (
                        body["connection"]["name"], body["source"]["name"], body["source"]["table"], o["column"],
                        HOW.get(o["how"], "not made from a source column"), ", ".join(map(str, c["steps"])), body["destination"]["name"],
                        t["table_ref"], c["name"], c["type"], "yes" if c["sure"] else "no", c.get("why", ""),
                        ", ".join(sorted(tagged.get((t["table_ref"], c["name"].lower()), ()))), owner)])
        yield out.getvalue()
        out.seek(0)
        out.truncate()
    if tail := out.getvalue():
        yield tail
