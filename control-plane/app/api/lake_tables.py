"""The lake tables we know of, with their columns. The console needs them to offer names and to say what
nobody has checked yet."""
from datetime import datetime
from typing import List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends
from pydantic import BaseModel, Field
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, get_current_user
from app.api.platform.deps import scoped
from app.database import get_db
from app.models.platform import LakeTableStat

router = APIRouter()


class LakeTable(BaseModel):
    table_ref: str
    connection_id: Optional[UUID]
    destination_id: Optional[UUID]
    region: Optional[str]
    columns: Optional[List[str]] = Field(description="Lower case. Null while the table was never measured")
    measured_at: Optional[datetime]


@router.get("/tables", response_model=List[LakeTable])
def list_lake_tables(db: Session = Depends(get_db), user: CurrentUser = Depends(get_current_user)):
    from app.services.platform import access_tables, upkeep_destinations

    places = upkeep_destinations.lake_tables(db, user.bank_id)
    measured = dict(scoped(db.query(LakeTableStat.table_ref, func.max(LakeTableStat.measured_at)), LakeTableStat, user)
                    .group_by(LakeTableStat.table_ref).all())
    return [LakeTable(table_ref=ref, region=facts.region, columns=facts.columns, measured_at=measured.get(ref),
                      connection_id=places.get(ref, {}).get("connection_id"),
                      destination_id=places.get(ref, {}).get("destination_id"))
            for ref, facts in access_tables.load(db, user.bank_id).items()]
