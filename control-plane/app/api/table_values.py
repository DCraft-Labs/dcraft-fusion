"""Values that seem wrong: look at a sample of the source, say that something is normal, or make it a rule."""
import copy
from datetime import datetime
from typing import Any, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.api.connections import _get_connection_by_id
from app.auth.dependencies import get_current_user, require_permission
from app.database import get_db
from app.models.auth import User
from app.models.connection import Stream
from app.models.contracts import DataContract
from app.models.table_watch import TableCheck, TableLimit
from app.services.platform import connect_tables, contracts_body, contracts_store, sample_rows
from app.services.platform.lineage_graph import newest_schemas
from app.services.table_watch import rounds, values, values_round

router = APIRouter()


class Finding(BaseModel):
    column: str
    kind: str = Field(description=", ".join(values.KINDS))
    rows: int = Field(description="In how many of the rows that were looked at")
    of: int
    examples: List[Any] = []
    hidden: bool = Field(False, description="The column may hold personal data, so no values are shown")
    rule: Optional[dict] = Field(None, description="What a data contract could say to keep such values out")
    since: Optional[datetime] = None
    normal: bool = False


class Look(BaseModel):
    source_table: str = Field(max_length=512)


class Said(Look):
    column: str = Field(max_length=255)
    kind: str = Field(max_length=40)


class Normal(Said):
    normal: bool = True


class Looked(BaseModel):
    rows: int
    findings: List[Finding]


def _stream(db: Session, connection_id: UUID, source_table: str) -> Stream:
    for stream in db.query(Stream).filter(Stream.connection_id == connection_id):
        if rounds.name_of(stream) == source_table:
            return stream
    raise HTTPException(status.HTTP_404_NOT_FOUND, "This connection has no such table")


def _own(db: Session, conn, source_table: str, by: UUID) -> TableLimit:
    row = rounds.limits_of(db, conn.connection_id).get(source_table)
    if row is None:
        row = TableLimit(connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id, source_table=source_table)
        db.add(row)
    row.updated_by = by
    return row


@router.post("/{connection_id}/table-checks/values/look", response_model=Looked, summary="Look at some rows of the source now. Nothing is kept")
def look_now(connection_id: UUID, body: Look, db: Session = Depends(get_db), user: User = Depends(require_permission("connections:update"))):
    """Look at some rows of the source for values that seem wrong. Nothing of them is kept."""
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    stream = _stream(db, connection_id, body.source_table)
    try:
        sample = sample_rows.read(conn.source, stream.source_schema_name or "", stream.source_table_name, 1000,
                                  list(stream.primary_keys or []), stream.cursor_field)
    except Exception as exc:
        said = str(exc) if isinstance(exc, sample_rows.NoSample) else "No sample could be read from the source."
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, said) from exc
    copied = stream.selected_columns
    rows = [{k: v for k, v in row.items() if copied is None or k in copied} for row in values_round.typed(sample.columns, sample.rows)]
    # Tags are kept for the columns of the copy, so a renamed column is asked for under its new name.
    names = stream.column_mapping or {}
    rows = [{names.get(k) if isinstance(names.get(k), str) else k: v for k, v in row.items()} for row in rows]
    found = values_round.findings_in(db, conn.bank_id, connect_tables.ref_of(stream, conn.destination), rows)
    own = rounds.limits_of(db, connection_id).get(body.source_table)
    return Looked(rows=len(rows), findings=values_round.shown(found, own))


@router.put("/{connection_id}/table-checks/values/normal", status_code=status.HTTP_204_NO_CONTENT)
def set_normal(connection_id: UUID, body: Normal, db: Session = Depends(get_db), user: User = Depends(require_permission("connections:update"))):
    """"That is normal": this column is not reported for this any more, until somebody takes it back."""
    if body.kind not in values.KINDS:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, "There is no such kind of finding")
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    _stream(db, connection_id, body.source_table)
    row = _own(db, conn, body.source_table, user.user_id)
    kept = [n for n in row.normal_values or [] if (n["column"], n["kind"]) != (body.column, body.kind)]
    row.normal_values = kept + ([{"column": body.column, "kind": body.kind}] if body.normal else [])
    db.commit()


@router.post("/{connection_id}/table-checks/values/rule", summary="Make the data contract of the table keep such values out, with a warning")
def make_rule(connection_id: UUID, body: Said, db: Session = Depends(get_db), user: User = Depends(require_permission("platform:write"))):
    """Make the data contract of the table keep such values out, with a warning."""
    conn = _get_connection_by_id(db, connection_id, user, include_streams=False)
    stream = _stream(db, connection_id, body.source_table)
    check = db.query(TableCheck).filter(TableCheck.connection_id == connection_id, TableCheck.source_table == body.source_table).first()
    found = next((f for f in (check.value_findings if check else []) if (f["column"], f["kind"]) == (body.column, body.kind)), None)
    if found is None or not found.get("rule"):
        raise HTTPException(status.HTTP_404_NOT_FOUND, "There is no rule to make from this")
    # A contract is about the rows as the source sends them, the finding about the columns of the copy.
    names = {to: source for source, to in (stream.column_mapping or {}).items() if isinstance(to, str)}
    column = names.get(body.column, body.column)
    old = db.query(DataContract).filter(DataContract.stream_id == stream.stream_id).first()
    plain = copy.deepcopy(old.body) if old else None
    if plain is None:
        schema = newest_schemas(db, [connection_id]).get((connection_id, stream.source_schema_name or "", stream.source_table_name))
        if schema and schema.columns:
            plain = contracts_body.draft(schema.columns, stream.primary_keys or schema.primary_keys or [])
    if plain is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, "The source has not sent the columns of this table yet. Try again after its first load.")
    agreed = next((c for c in plain["columns"] if c["name"].lower() == column.lower()), None)
    if agreed is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY,
                            f"The source sends no column {column}: it is made by a transform step, and a contract is about the source.")
    for field, given in found["rule"].items():
        agreed[field] = sorted(set(agreed.get(field) or []) | set(given)) if field == "forbidden" else given
    try:
        contracts_store.save(db, conn, stream, contracts_body.Body.model_validate(plain), by=user.user_id, enabled=old.enabled if old else True,
                             reason=f"{body.column}: rule made from what was found in the copy", expected=old.number if old else 0)
    except (ValueError, contracts_store.Conflict) as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, str(exc)) from exc
    db.commit()
    return {"column": column}
