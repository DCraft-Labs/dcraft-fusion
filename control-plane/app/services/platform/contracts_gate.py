"""Asked by the capture side before it goes on with a changed table."""
from __future__ import annotations

from typing import Any, List

from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.contracts import DataContract
from app.services.platform.contracts_body import schema_breaks


def breaks(db: Session, connection: Connection, stream: Stream, columns: List[dict], primary_keys: List[str]) -> List[str]:
    """Why the table has to wait for a person, in plain sentences; empty: go on.

    ``columns``: ``{name, type, nullable}`` as they are registered. Only contracts that say "hold the
    table" answer here; one that only warns raises its alert by itself. Reads one row and nothing else.
    """
    found: Any = db.query(DataContract.body).filter(DataContract.stream_id == stream.stream_id, DataContract.enabled.is_(True)).first()
    if found is None or found[0].get("on_schema") != "hold":
        return []
    return [f"{text} The data contract of this table does not allow it." for text in schema_breaks(found[0], columns, primary_keys)]
