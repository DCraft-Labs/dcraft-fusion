"""The sources and destinations that the ``connect`` service reads and writes.

Each group has one file that describes its connectors: what a person has to fill in, and which
of it is secret. The console draws its forms from this, so a new connector needs no screen.
The code that talks to the system is in ``platform-go/internal/connect/<connector_type>``.
"""
from __future__ import annotations

from typing import Dict, List, Optional, Tuple

from app.connectors import apps, databases, streams, vectors, warehouses
from app.connectors.spec import Connector, Field

ALL: List[Connector] = [c for group in (databases, streams, apps, warehouses, vectors) for c in group.CONNECTORS]
_BY_KIND: Dict[Tuple[str, str], Connector] = {(c.category, c.connector_type): c for c in ALL}
if len(_BY_KIND) != len(ALL):
    raise RuntimeError("two connectors have the same category and type")


def find(category: str, connector_type: Optional[str]) -> Optional[Connector]:
    return _BY_KIND.get((category, (connector_type or "").lower()))


def types(category: str) -> Tuple[str, ...]:
    return tuple(c.connector_type for c in ALL if c.category == category)


__all__ = ["ALL", "Connector", "Field", "find", "types"]
