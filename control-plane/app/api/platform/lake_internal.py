"""Routes for the Go lake writers (``cdc-sink-go`` and ``lakeops``). Not for browsers.

Destination settings include passwords: they are returned here, over the worker token,
so that no message, job or log has to carry them.
"""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field, model_validator
from redis.exceptions import RedisError
from sqlalchemy import text
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.api.platform import upkeep_internal
from app.api.platform.deps import worker_token
from app.database import get_db
from app.models.connection import Connection
from app.models.platform import NO_BANK, LakeTableStat
from app.models.system import Alert
from app.services.platform import evidence, upkeep_dead_letters as dead_letters
from app.services.platform import lake_shared
from app.services.platform import upkeep_destinations as destinations, upkeep_history as history, upkeep_scheduler as scheduler

router = APIRouter(dependencies=[Depends(worker_token)])
router.include_router(upkeep_internal.router)


def _settings(dest) -> Dict[str, Any]:
    if dest is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Destination not found")
    try:
        return destinations.settings_of(dest)
    except destinations.Unsupported as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc))


@router.get("/destinations/{destination_id}")
def get_destination(destination_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    return _settings(destinations.find_destination(db, destination_id))


@router.get("/connections/{connection_id}/destination")
def get_connection_destination(connection_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    return {**_settings(destinations.of_connection(db, connection_id)),
            "shared_tables": destinations.shared_tables(db, connection_id), **history.for_writer(db, connection_id)}


class AlertIn(BaseModel):
    connection_id: UUID
    alert_type: str = Field(max_length=Alert.alert_type.type.length)  # longer would fail when stored, and be lost
    severity: Literal["info", "warning", "critical"]
    title: str = Field(max_length=500)
    message: str = Field(max_length=4000)
    context: Dict[str, Any] = Field(default_factory=dict)


@router.post("/alerts", status_code=status.HTTP_204_NO_CONTENT)
def raise_alert(payload: AlertIn, db: Session = Depends(get_db)) -> Response:
    """The sink reports a problem that does not stop it. An open alert of the same kind is updated, not repeated."""
    conn = db.query(Connection).filter(Connection.connection_id == payload.connection_id).first()
    if conn is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    alert = (db.query(Alert).filter(Alert.connection_id == conn.connection_id, Alert.alert_type == payload.alert_type,
                                    Alert.title == payload.title, Alert.resolved.is_(False)).first())
    if alert is None:
        alert = Alert(connection_id=conn.connection_id, bank_id=conn.bank_id, sub_tenant_id=conn.sub_tenant_id,
                      alert_type=payload.alert_type, title=payload.title, resolved=False)
        db.add(alert)
        seen = 0
    else:
        seen = int((alert.alert_context or {}).get("count") or 0)
    alert.severity, alert.message = payload.severity, payload.message
    count = int(payload.context.get("count") or 1)
    # "total": the sink counted all there are now, not only the ones that are new.
    alert.alert_context = {**payload.context, "count": count if payload.context.get("total") else seen + count}
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


class LetterChoice(BaseModel):
    """Which messages. ``all`` has to be said, so that a forgotten filter does not mean everything."""

    table_ref: Optional[str] = Field(None, max_length=512)
    reason: Optional[str] = Field(None, max_length=4000)
    all: bool = False
    actor: str = Field(min_length=1, max_length=255)

    @model_validator(mode="after")
    def _chosen(self) -> "LetterChoice":
        if self.all == (self.table_ref is not None or self.reason is not None):
            raise ValueError("give a table_ref or a reason, or set all, but not both")
        return self


class ReplayIn(LetterChoice):
    force: bool = False  # also messages whose rows may have changed again since: old values can then replace newer ones


def _connection(db: Session, connection_id: UUID) -> Connection:
    conn = db.query(Connection).filter(Connection.connection_id == connection_id).first()
    if conn is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Connection not found")
    return conn


def _no_redis() -> HTTPException:
    return HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="Redis does not answer")


@router.get("/connections/{connection_id}/dead-letters")
def list_dead_letters(connection_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    """Messages the sink set aside, counted by table and reason. Never their rows."""
    _connection(db, connection_id)
    try:
        return dead_letters.summary(connection_id)
    except RedisError:
        raise _no_redis()


@router.post("/connections/{connection_id}/dead-letters/replay", status_code=status.HTTP_202_ACCEPTED)
def replay_dead_letters(connection_id: UUID, payload: ReplayIn, db: Session = Depends(get_db)) -> Dict[str, int]:
    """The sink does the work: a message leaves the list once its rows are in the lake."""
    conn = _connection(db, connection_id)
    _note(db, conn, payload, "replay", requested=True, force=payload.force)
    try:
        return dead_letters.replay(connection_id, payload.table_ref, payload.reason, payload.force)
    except dead_letters.CannotReplay as exc:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=str(exc))
    except RedisError:
        raise _no_redis()


@router.post("/connections/{connection_id}/dead-letters/discard")
def discard_dead_letters(connection_id: UUID, payload: LetterChoice, db: Session = Depends(get_db)) -> Dict[str, int]:
    conn = _connection(db, connection_id)
    _note(db, conn, payload, "discard", requested=True)
    try:
        result = dead_letters.discard(connection_id, payload.table_ref, payload.reason)
    except RedisError:
        raise _no_redis()
    _note(db, conn, payload, "discard", **result)
    return result


def _note(db: Session, conn: Connection, choice: LetterChoice, action: str, **more: Any) -> None:
    """The request is written first: Redis is not part of the transaction, and a discard cannot be undone."""
    evidence.append(db, bank_id=conn.bank_id, actor=choice.actor, kind="dead_letters", subject=str(conn.connection_id),
                    body={"action": action, "table_ref": choice.table_ref, "by_reason": choice.reason is not None, **more})
    db.commit()


class PartitionIn(BaseModel):
    values: Dict[str, str]
    bytes: int
    rows: int


class StatsIn(BaseModel):
    destination_id: UUID
    bank_id: Optional[UUID] = None
    table_ref: str = Field(max_length=512)
    format_version: int
    snapshot_id: Optional[int] = None
    row_count: int
    total_bytes: int
    data_files: int
    small_files: int
    delete_files: int
    snapshots: int
    partition_columns: List[str]
    column_bytes: Dict[str, int]
    partitions: List[PartitionIn] = []
    partitions_complete: bool = False
    sequence_number: int = 0
    columns: List[upkeep_internal.ColumnIn] = []
    key_columns: List[str] = []
    notes: List[str] = []


@router.post("/stats", status_code=status.HTTP_204_NO_CONTENT)
def save_stats(payload: StatsIn, db: Session = Depends(get_db)) -> Response:
    """Newest numbers of one table. Replaces the earlier ones."""
    # A number the table has no column for yet is left out: the partition sizes come with the cost module.
    values = {k: v for k, v in payload.model_dump().items() if hasattr(LakeTableStat, k)}
    values["measured_at"] = datetime.now(timezone.utc)
    values["health"] = scheduler.assess(LakeTableStat(**values))[0]
    db.execute(insert(LakeTableStat).values(**values).on_conflict_do_update(
        index_elements=[text(f"coalesce(bank_id, '{NO_BANK}'::uuid)"),
                        text(f"coalesce(destination_id, '{NO_BANK}'::uuid)"), text("table_ref")],
        set_={k: v for k, v in values.items() if k not in ("bank_id", "destination_id", "table_ref")}))
    upkeep_internal.save_facts(db, payload.bank_id, payload.destination_id, payload.table_ref, payload.columns,
                               payload.key_columns, payload.notes, payload.sequence_number)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@router.post("/schedule")
def queue_due_upkeep(db: Session = Depends(get_db)) -> Dict[str, int]:
    """Called by ``lakeops`` about once a minute."""
    queued = scheduler.queue_due(db)
    lake_shared.look_now_and_then(db)
    return {"queued": queued}
