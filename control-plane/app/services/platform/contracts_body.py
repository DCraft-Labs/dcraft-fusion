"""What a data contract can say, and what of it the writers check on every row.

A contract is about the rows as the source sends them, before the transform steps. So it means the
same for every destination, and a step cannot hide that the source broke it.
"""
from __future__ import annotations

import re
from decimal import Decimal, InvalidOperation
from typing import Any, Dict, List, Literal, Optional, get_args

from pydantic import BaseModel, ConfigDict, Field, model_validator

ColumnType = Literal["boolean", "int", "long", "float", "double", "decimal", "date", "time", "timestamp", "timestamptz",
                     "string", "binary", "struct", "list"]
TYPES = get_args(ColumnType)
NUMBERS = ("int", "long", "decimal", "float", "double")
SCHEMA = "schema"  # the rule about names, types and key of the columns
RowAction = Literal["warn", "aside", "hold"]
SchemaAction = Literal["warn", "hold"]
_NUMBER = re.compile(r"-?\d+(\.\d+)?([eE][+-]?\d+)?")


class Agreed(BaseModel):
    """One column."""
    model_config = ConfigDict(extra="forbid")

    name: str = Field(min_length=1, max_length=255)
    type: Optional[ColumnType] = Field(None, description="Empty: any type")
    required: bool = False
    allowed: Optional[List[str]] = Field(None, max_length=1000, description="Empty: every value. An empty field is not judged here, see required")
    forbidden: Optional[List[str]] = Field(None, max_length=1000, description="Values that must not appear, such as 999 or an empty text")
    action: Optional[RowAction] = Field(None, description="For this column instead of on_rows")
    description: str = Field("", max_length=1000)

    @model_validator(mode="after")
    def _ruled_out(self) -> "Agreed":
        if not self.forbidden:
            self.forbidden = None
            return self
        if self.type in ("struct", "list", "binary"):
            raise ValueError(f"{self.name}: forbidden values are not possible for a {self.type}")
        if self.type in NUMBERS:
            if wrong := [v for v in self.forbidden if not _NUMBER.fullmatch(v.strip())]:
                raise ValueError(f"{self.name}: {wrong[0]} is not a number")
            self.forbidden = [number_text(v.strip()) for v in self.forbidden]
        if any(len(v) > 1000 for v in self.forbidden):
            raise ValueError(f"{self.name}: a forbidden value can have at most 1000 characters")
        self.forbidden = list(dict.fromkeys(self.forbidden))
        return self

    @model_validator(mode="after")
    def _values(self) -> "Agreed":
        if self.allowed is None:
            return self
        if not self.allowed:
            raise ValueError(f"{self.name}: name at least one allowed value, or leave the list out")
        if self.type in ("struct", "list", "binary"):
            raise ValueError(f"{self.name}: allowed values are not possible for a {self.type}")
        if self.type in NUMBERS:
            if wrong := [v for v in self.allowed if not _NUMBER.fullmatch(v.strip())]:
                raise ValueError(f"{self.name}: {wrong[0]} is not a number")
            self.allowed = [number_text(v.strip()) for v in self.allowed]
        if any(len(v) > 1000 for v in self.allowed):
            raise ValueError(f"{self.name}: an allowed value can have at most 1000 characters")
        self.allowed = list(dict.fromkeys(self.allowed))
        return self


class Body(BaseModel):
    model_config = ConfigDict(extra="forbid")

    description: str = Field("", max_length=4000)
    columns: List[Agreed] = Field(min_length=1, max_length=2000)
    keys: List[str] = Field([], max_length=64, description="Empty: the key is not part of the contract")
    on_rows: RowAction = "warn"
    on_schema: SchemaAction = "warn"
    links_hold: bool = Field(False, description="Rows of this table must point at rows that exist, as far as the links are looked at")
    fresh_minutes: Optional[int] = Field(None, ge=1, le=525_600, description="How far the copy may be behind the source")

    @model_validator(mode="after")
    def _once(self) -> "Body":
        names = [c.name.lower() for c in self.columns]
        if len(set(names)) != len(names):
            raise ValueError("A column is named twice")
        if missing := [k for k in self.keys if k.lower() not in names]:
            raise ValueError(f"The key column {missing[0]} is not one of the columns")
        return self


def number_text(text: str) -> str:
    """One way to write a number: 7, 7.0 and 7e0 are the same. The writers have the same function."""
    if not any(c in text for c in ".eE"):
        return text
    try:
        plain = format(Decimal(text), "f")
    except InvalidOperation:
        return text
    return plain.rstrip("0").rstrip(".") if "." in plain else plain


def rules(body: Dict[str, Any]) -> List[Dict[str, Any]]:
    """What a writer looks at in every row."""
    out = []
    for c in body["columns"]:
        action = c.get("action") or body["on_rows"]
        if c.get("required"):
            out.append({"id": f"required:{c['name']}", "column": c["name"], "check": "required", "action": action})
        if c.get("allowed"):
            out.append({"id": f"allowed:{c['name']}", "column": c["name"], "check": "allowed", "action": action,
                        "values": c["allowed"], "number": c.get("type") in NUMBERS})
        if c.get("forbidden"):  # .get: contracts saved before there were forbidden values
            out.append({"id": f"forbidden:{c['name']}", "column": c["name"], "check": "forbidden", "action": action,
                        "values": c["forbidden"], "number": c.get("type") in NUMBERS})
    return out


def words(rule_id: str) -> str:
    kind, _, column = rule_id.partition(":")
    return {"required": f"{column} is empty", "allowed": f"{column} has a value that is not allowed",
            "forbidden": f"{column} has a value that the contract rules out",
            SCHEMA: "the columns are not as agreed"}.get(kind, rule_id)


def schema_breaks(body: Dict[str, Any], columns: List[Dict[str, Any]], keys: List[str]) -> List[str]:
    """How a list of columns differs from what was agreed. New columns are no break."""
    now = {c["name"].lower(): c for c in columns}
    out = []
    for c in body["columns"]:
        found = now.get(c["name"].lower())
        if found is None:
            out.append(f"The column {c['name']} is gone.")
        elif c.get("type") and found.get("type") != c["type"]:
            out.append(f"The column {c['name']} is now {found.get('type')}, agreed is {c['type']}.")
    if body.get("keys") and [k.lower() for k in body["keys"]] != [k.lower() for k in keys]:
        out.append(f"The key is now {', '.join(keys) or 'missing'}, agreed is {', '.join(body['keys'])}.")
    return out


def draft(columns: List[Dict[str, Any]], keys: List[str]) -> Dict[str, Any]:
    """A contract that says what is so today."""
    lower = {k.lower() for k in keys}
    return Body(columns=[Agreed(name=c["name"], type=c.get("type") if c.get("type") in TYPES else None,
                                required=c["name"].lower() in lower or c.get("nullable") is False) for c in columns],
                keys=[c["name"] for k in keys for c in columns if c["name"].lower() == k.lower()]).model_dump()
