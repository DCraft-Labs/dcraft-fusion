"""Column lineage, and the people who answer for tables."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, status
from fastapi.responses import StreamingResponse
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.database import get_db
from app.services.platform import lineage_export, lineage_search, lineage_versions, table_owners
from app.services.platform.lineage_places import Dataset

router = APIRouter()
can_write = require_permission("platform:write")
At = Query(None, description="A moment in the past, with its time zone. Empty: now")


class Owner(BaseModel):
    user_id: UUID
    name: str
    active: bool


class TableLine(BaseModel):
    stream_id: UUID
    connection_id: UUID
    connection_name: str
    enabled: bool
    source: str
    source_table: str
    destination: str
    table_ref: str
    columns: int
    not_sure: int
    known: Literal["sent", "discovered", "unknown"]
    owner: Optional[Owner]


class Tables(BaseModel):
    recorded_since: Optional[datetime]
    tables: List[TableLine]


class OwnerIn(BaseModel):
    table_ref: str = Field(min_length=3, max_length=512, pattern=r"^[^.\s][^.]*\..+$")
    user_id: Optional[UUID] = Field(None, description="Empty takes the person off the table")


def _tables(db: Session, user: CurrentUser, at: Optional[datetime]) -> List[Dict[str, Any]]:
    if at is None:
        return lineage_versions.at(db, user.bank_id, None)
    if at.tzinfo is None:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The moment needs a time zone, such as 2026-03-03T12:00:00Z")
    since = lineage_versions.recorded_since(db, user.bank_id)
    if since is None or at < since:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=(
            f"Nothing was recorded at that time. The record starts at {since:%Y-%m-%d %H:%M} UTC." if since else "Nothing has been recorded yet."))
    return lineage_versions.at(db, user.bank_id, at)


@router.get("/tables", response_model=Tables, summary="Every copied table, now or at a moment in the past")
def list_tables(at: Optional[datetime] = At, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Tables:
    owners = table_owners.of_many(db, user.bank_id)
    out = []
    for item in _tables(db, user, at):
        body = item["body"]
        columns = [c for t in body["targets"] for c in t["columns"]]
        out.append(TableLine(
            stream_id=item["stream_id"], connection_id=item["connection_id"], connection_name=body["connection"]["name"], enabled=body["enabled"],
            source=body["source"]["name"], source_table=body["source"]["table"], destination=body["destination"]["name"],
            table_ref=body["targets"][0]["table_ref"], columns=len(columns), not_sure=sum(not c["sure"] for c in columns),
            known=body["source"]["known"], owner=owners.get(body["targets"][0]["table_ref"])))
    return Tables(recorded_since=lineage_versions.recorded_since(db, user.bank_id), tables=sorted(out, key=lambda t: (t.table_ref, t.connection_name)))


@router.get("/tables/{stream_id}", summary="Where every column of one table comes from")
def one_table(stream_id: UUID, at: Optional[datetime] = At, db: Session = Depends(get_db),
              user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    item = next((i for i in _tables(db, user, at) if i["stream_id"] == stream_id), None)
    if item is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This table was not copied" + (" at that time" if at else ""))
    tagged = lineage_search.tags(db, user.bank_id)
    for t in item["body"]["targets"]:
        for c in t["columns"]:
            c["tags"] = sorted(tagged.get((t["table_ref"], c["name"].lower()), ()))
    refs = [t["table_ref"] for t in item["body"]["targets"]]
    return {"stream_id": stream_id, "connection_id": item["connection_id"], "valid_from": item["valid_from"], **item["body"],
            "owners": table_owners.of_many(db, user.bank_id, refs)}


@router.get("/tables/{stream_id}/versions", summary="How the origin of its columns changed")
def versions(stream_id: UUID, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return lineage_versions.of_table(db, user.bank_id, stream_id)


@router.get("/search", summary="Find columns by their name or table")
def search(q: str = Query(min_length=1, max_length=255), at: Optional[datetime] = At, db: Session = Depends(get_db),
           user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return lineage_search.find(_graph(db, user, at), q)


@router.get("/trace", summary="Where a column comes from, and where it goes")
def trace(namespace: str = Query(max_length=1024), dataset: str = Query(max_length=1024), column: str = Query(max_length=255),
          at: Optional[datetime] = At, db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    found = lineage_search.trace(_graph(db, user, at), (Dataset(namespace, dataset).key, column.lower()))
    if found["column"] is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This column is not known" + (" at that time" if at else ""))
    return found


def _graph(db: Session, user: CurrentUser, at: Optional[datetime]) -> lineage_search.Graph:
    return lineage_search.build(_tables(db, user, at), lineage_search.tags(db, user.bank_id))


@router.get("/untagged", summary="Columns without a tag that hold what a tagged column holds")
def untagged(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> List[Dict[str, Any]]:
    return [u._asdict() for u in lineage_search.untagged(_tables(db, user, None), lineage_search.tags(db, user.bank_id))]


@router.get("/export", summary="For other tools: OpenLineage events or CSV")
def export(format: Literal["openlineage", "csv"], stream_id: Optional[UUID] = None, at: Optional[datetime] = At,
           db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> StreamingResponse:
    tables = [i for i in _tables(db, user, at) if stream_id is None or i["stream_id"] == stream_id]
    owners = table_owners.of_many(db, user.bank_id)
    if format == "csv":
        body, kind, name = lineage_export.as_csv(tables, lineage_search.tags(db, user.bank_id), owners), "text/csv", "lineage.csv"
    else:
        body, kind, name = lineage_export.openlineage(tables, owners, at or datetime.now(timezone.utc)), "application/x-ndjson", "lineage.openlineage.ndjson"
    return StreamingResponse(body, media_type=kind, headers={"Content-Disposition": f'attachment; filename="{name}"'})


# ── People who answer for tables ────────────────────────────────────────────
@router.get("/owners", response_model=Dict[str, Owner], summary="The responsible person of every table that has one")
def owners(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)) -> Dict[str, Any]:
    return table_owners.of_many(db, user.bank_id)


@router.get("/people", summary="Who can be responsible for a table")
def people(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> List[Dict[str, Any]]:
    return table_owners.candidates(db, user.bank_id)


@router.put("/owners", response_model=Optional[Owner], summary="Name the responsible person of a table")
def set_owner(body: OwnerIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Optional[Dict[str, Any]]:
    try:
        table_owners.put(db, user.bank_id, body.table_ref, body.user_id, user.user_id)
    except table_owners.Refused as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    db.commit()
    return table_owners.of(db, user.bank_id, body.table_ref.strip())
