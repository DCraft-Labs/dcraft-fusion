"""How a connector is described."""
from __future__ import annotations

from typing import Any, List, Literal, Optional

from pydantic import BaseModel, ConfigDict, model_validator


class Field(BaseModel):
    model_config = ConfigDict(extra="forbid")

    key: str                      # name in the settings, as the Go connector reads it
    label: str
    kind: Literal["text", "number", "switch", "choice", "long_text", "host_key"] = "text"
    secret: bool = False          # stored encrypted and never sent back
    address: bool = False         # says which system is called. Changing it asks for the secrets again
    guards: bool = False          # says how the called system must prove who it is. Changing it asks for the secrets again
    required: bool = False
    default: Any = None
    choices: List[str] = []
    help: str = ""                # one short sentence, only where the label is not enough
    show_if: Optional[dict] = None  # {"auth": "key"}: show and check only while auth is "key"
    managed: bool = False         # set by a page of its own, so the form leaves it out


class Connector(BaseModel):
    model_config = ConfigDict(extra="forbid")

    connector_type: str           # lower case; the name the Go connector registers
    category: Literal["source", "destination"]
    name: str
    group: Literal["databases", "streams", "files", "apps", "warehouses", "vectors"]
    fields: List[Field]
    # A source without a change log: a column that grows with every change, chosen for each table.
    cursor: Literal["none", "optional", "required"] = "none"
    live_changes: bool = False    # a source that sees deletes and every change
    erases_people: bool = False   # a destination whose Go code has Erase
    needs: str = ""               # what a person must prepare first, in one or two sentences

    @model_validator(mode="after")
    def _keys_once(self) -> "Connector":
        keys = [f.key for f in self.fields]
        if len(set(keys)) != len(keys):
            raise ValueError(f"{self.connector_type}: a field key is used twice")
        return self
