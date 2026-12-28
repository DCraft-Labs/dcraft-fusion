"""A contract as a document of the Open Data Contract Standard (https://bitol-io.github.io/open-data-contract-standard)."""
from __future__ import annotations

from typing import Any, Dict, Optional

import yaml

from app.services.platform.lineage_places import Dataset

VERSION = "v3.1.0"
_LOGICAL = {"boolean": "boolean", "int": "integer", "long": "integer", "float": "number", "double": "number", "decimal": "number", "date": "date",
            "time": "time", "timestamp": "timestamp", "timestamptz": "timestamp", "string": "string", "binary": "string", "struct": "object", "list": "array"}


def as_odcs(contract_id: Any, number: int, enabled: bool, body: Dict[str, Any], table_ref: str, at: Dataset,
            owner: Optional[Dict[str, Any]], tags: Dict[str, set]) -> str:
    keys = [k.lower() for k in body.get("keys") or []]
    schema, _, table = table_ref.partition(".")
    document: Dict[str, Any] = {
        "apiVersion": VERSION, "kind": "DataContract", "id": str(contract_id), "version": f"{number}.0.0",
        "status": "active" if enabled else "retired", "name": table_ref,
        "schema": [{"name": table, "logicalType": "object", "physicalType": "table", "physicalName": f"{schema}.{table}",
                    "properties": [_property(c, body["on_rows"], keys, tags.get(c["name"].lower(), set())) for c in body["columns"]]}],
        # What the standard has no field for.
        "customProperties": [{"property": "onBrokenRows", "value": body["on_rows"]}, {"property": "onChangedColumns", "value": body["on_schema"]},
                             {"property": "checkedOn", "value": "rows as the source sends them, before the transform steps"},
                             {"property": "openLineageDataset", "value": f"{at.namespace} {at.name}"}],
    }
    if body.get("description"):
        document["description"] = {"purpose": body["description"]}
    if body.get("fresh_minutes"):
        document["slaProperties"] = [{"property": "latency", "value": body["fresh_minutes"], "unit": "minutes", "element": table}]
    if owner:
        document["team"] = {"members": [{"username": owner["name"], "role": "owner"}]}
    return yaml.safe_dump(document, sort_keys=False, allow_unicode=True)


def _property(c: Dict[str, Any], on_rows: str, keys: list, tags: set) -> Dict[str, Any]:
    out: Dict[str, Any] = {"name": c["name"]}
    if c.get("type"):
        out.update(logicalType=_LOGICAL[c["type"]], physicalType=c["type"])
    if c["name"].lower() in keys:
        out.update(primaryKey=True, primaryKeyPosition=keys.index(c["name"].lower()) + 1)
    out["required"] = bool(c.get("required"))
    if c.get("description"):
        out["description"] = c["description"]
    if limited := sorted(tags - {"none"}):
        out.update(classification="restricted", tags=limited)
    severity = {"warn": "warning"}.get(c.get("action") or on_rows, "error")
    quality = []
    if c.get("required"):
        quality.append({"metric": "nullValues", "mustBe": 0, "severity": severity})
    if c.get("forbidden"):
        quality.append({"metric": "missingValues", "arguments": {"missingValues": c["forbidden"]}, "mustBe": 0, "severity": severity})
    if c.get("allowed"):
        quality.append({"metric": "invalidValues", "arguments": {"validValues": c["allowed"]}, "mustBe": 0, "severity": severity})
    if quality:
        out["quality"] = quality
    return out
