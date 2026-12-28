"""Sources and destinations of the connect service: for people, and for the service itself."""
from __future__ import annotations

from datetime import datetime
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Response, status
from pydantic import BaseModel, Field
from sqlalchemy import text
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session

from app import connectors
from app.api.platform.deps import worker_token
from app.auth.dependencies import CurrentUser, get_current_user, require_permission
from app.auth.outside_calls import one_of_few
from app.auth.rules_right import keep_directory, may_set_rules
from app.auth.scope import beside, in_reach
from app.database import get_db
from app.models.capture import ConnectorState
from app.models.connection import Connection, Stream
from app.models.connector import ConnectorDefinition
from app.models.source_destination import Destination, Source
from app.services import keys as customer_keys
from app.services.audit_log import record_audit
from app.services.platform import (
    capture_columns, capture_holds, capture_loads, capture_modes, capture_source_settings, capture_tables, capture_tunnel, connect_settings, connect_tables, residency_gate, rights_gate,
    webhook_addresses,
)

router = APIRouter()
internal = APIRouter(dependencies=[Depends(worker_token)])


class SystemIn(BaseModel):
    name: str = Field(min_length=1, max_length=255)
    connector_type: str
    settings: Dict[str, Any] = {}


class SystemPatch(BaseModel):
    name: Optional[str] = Field(None, min_length=1, max_length=255)
    settings: Optional[Dict[str, Any]] = None


class CheckIn(BaseModel):
    id: Optional[UUID] = None  # a saved source or destination, whose secrets need not be typed again
    category: Literal["source", "destination"]
    connector_type: str
    settings: Dict[str, Any] = {}


class CheckOut(BaseModel):
    ok: bool
    message: str
    latency_ms: Optional[int] = None


class SystemOut(BaseModel):
    id: UUID
    name: str
    connector_type: str
    status: str
    settings: Dict[str, Any]


def _connector(category: str, kind: str) -> connectors.Connector:
    found = connectors.find(category, kind)
    if found is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=f"There is no {category} of the type {kind}")
    return found


def _sealed(connector: connectors.Connector, given: Dict[str, Any], before: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    try:
        stored = connect_settings.seal(connector, given, before)
    except connect_settings.Invalid as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    if reason := capture_tunnel.why_not_connect(connector.connector_type, stored):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=reason)
    return webhook_addresses.settle(connector.connector_type, stored, before)


def _definition(db: Session, connector: connectors.Connector) -> ConnectorDefinition:
    found = db.query(ConnectorDefinition).filter(
        ConnectorDefinition.category == connector.category, ConnectorDefinition.connector_type == connector.connector_type,
        ConnectorDefinition.is_active.is_(True)).first()
    if found is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"{connector.name} is switched off on this installation")
    return found


def _out(row, category: str) -> SystemOut:
    config = row.config if category == "source" else row.connection_config
    return SystemOut(id=getattr(row, f"{category}_id"), name=getattr(row, f"{category}_name"), status=row.status,
                     connector_type=row.connector_definition.connector_type,
                     settings=connect_settings.hide(connect_settings.of(config)))


def _taken(db: Session, model, column, name: str, bank_id: Optional[UUID], sub_tenant_id: Optional[UUID], other_than=None) -> None:
    same = db.query(model).filter(column == name, beside(model, bank_id, sub_tenant_id), model.is_deleted.is_(False)).first()
    if same is not None and same is not other_than:
        raise HTTPException(status.HTTP_409_CONFLICT, detail=f"The name '{name}' is already in use")


@router.get("/types", response_model=List[connectors.Connector], summary="What can be connected, and what each needs")
def list_types(_user: CurrentUser = Depends(get_current_user)) -> List[connectors.Connector]:
    return [connect_settings.offered(c) for c in connectors.ALL]


@router.post("/check", response_model=CheckOut, summary="Try settings before saving them", dependencies=[Depends(one_of_few)])
def check_settings(payload: CheckIn, db: Session = Depends(get_db),
                   user: CurrentUser = Depends(get_current_user)) -> CheckOut:
    if not user.is_superuser and f"{payload.category}s:{'update' if payload.id else 'create'}" not in user.permissions:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="Not allowed")
    connector, before = _connector(payload.category, payload.connector_type), None
    if payload.id:
        row, before = _mine(db, payload.category, payload.id, user)
        if row.connector_definition.connector_type.lower() != connector.connector_type:
            raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="The type of a saved system cannot change")
    return _check(connector, connect_settings.unseal(_sealed(connector, payload.settings, before)))


def _check(connector: connectors.Connector, plain: Dict[str, Any]) -> CheckOut:
    try:
        return CheckOut(ok=True, message="Connected", latency_ms=connect_settings.check(connector, plain))
    except (connect_settings.Invalid, connect_settings.Unavailable) as exc:
        return CheckOut(ok=False, message=str(exc))


@router.post("/sources", response_model=SystemOut, status_code=status.HTTP_201_CREATED)
def create_source(payload: SystemIn, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(require_permission("sources:create"))) -> SystemOut:
    connector = _connector("source", payload.connector_type)
    _taken(db, Source, Source.source_name, payload.name, user.bank_id, user.sub_tenant_id)
    row = Source(source_name=payload.name, connector_definition=_definition(db, connector), connector_version="1.0.0",
                 host="", port=0, database_name="", username="", password_encrypted="", status="draft",
                 config={connect_settings.KEY: _sealed(connector, payload.settings)},
                 bank_id=user.bank_id, sub_tenant_id=user.sub_tenant_id, created_by=user.user_id)
    return _create(db, row, "source", user)


@router.post("/destinations", response_model=SystemOut, status_code=status.HTTP_201_CREATED)
def create_destination(payload: SystemIn, db: Session = Depends(get_db),
                       user: CurrentUser = Depends(require_permission("destinations:create"))) -> SystemOut:
    connector = _connector("destination", payload.connector_type)
    _taken(db, Destination, Destination.destination_name, payload.name, user.bank_id, user.sub_tenant_id)
    row = Destination(destination_name=payload.name, connector_definition=_definition(db, connector), connector_version="1.0.0",
                      status="active", connection_config={connect_settings.KEY: _sealed(connector, payload.settings)},
                      bank_id=user.bank_id, sub_tenant_id=user.sub_tenant_id)
    return _create(db, row, "destination", user)


def _create(db: Session, row, category: str, user: CurrentUser) -> SystemOut:
    db.add(row)
    db.commit()
    db.refresh(row)
    record_audit(db, f"{category}.create", user=user, resource_type=category, resource_id=str(getattr(row, f"{category}_id")),
                 details={"name": getattr(row, f"{category}_name"), "connector_type": row.connector_definition.connector_type})
    return _out(row, category)


def _mine(db: Session, category: str, row_id: UUID, user: CurrentUser):
    model = Source if category == "source" else Destination
    row = db.query(model).filter(getattr(model, f"{category}_id") == row_id, in_reach(model, user), model.is_deleted.is_(False)).first()
    config = None if row is None else row.config if category == "source" else row.connection_config
    if connect_settings.of(config) is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail=f"{category.capitalize()} not found")
    return row, connect_settings.of(config)


@router.patch("/sources/{source_id}", response_model=SystemOut)
def update_source(source_id: UUID, payload: SystemPatch, db: Session = Depends(get_db),
                  user: CurrentUser = Depends(require_permission("sources:update")),
                  rules: bool = Depends(may_set_rules)) -> SystemOut:
    if payload.settings is not None:
        _mine(db, "source", source_id, user)
        keep_directory(db, source_id, rules)
    return _update(db, "source", source_id, payload, user)


class AddressOut(BaseModel):
    path: str
    old_path: Optional[str] = None  # also works, for a source from before every source had an address of its own


@router.get("/sources/{source_id}/address", response_model=AddressOut, summary="Where the sender of a webhook delivers")
def webhook_address(source_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(require_permission("sources:read"))) -> AddressOut:
    row, _ = _mine(db, "source", source_id, user)
    if row.connector_definition.connector_type.lower() != webhook_addresses.KIND:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This source is not a webhook")
    return AddressOut(**webhook_addresses.paths(db, row))


@router.patch("/destinations/{destination_id}", response_model=SystemOut)
def update_destination(destination_id: UUID, payload: SystemPatch, db: Session = Depends(get_db),
                       user: CurrentUser = Depends(require_permission("destinations:update"))) -> SystemOut:
    return _update(db, "destination", destination_id, payload, user)


def _update(db: Session, category: str, row_id: UUID, payload: SystemPatch, user: CurrentUser) -> SystemOut:
    row, before = _mine(db, category, row_id, user)
    was_at = connect_tables.whereabouts(row) if category == "destination" else None
    if payload.name:
        model = type(row)
        _taken(db, model, getattr(model, f"{category}_name"), payload.name, row.bank_id, row.sub_tenant_id, other_than=row)
        setattr(row, f"{category}_name", payload.name)
    if payload.settings is not None:
        connector = _connector(category, row.connector_definition.connector_type)
        column = "config" if category == "source" else "connection_config"
        setattr(row, column, {**getattr(row, column), connect_settings.KEY: _sealed(connector, payload.settings, before)})
    if payload.settings is not None:
        rights_gate.require_system(db, row)
    if category == "destination" and payload.settings is not None:
        residency_gate.require_destination(db, row)
        connect_tables.refuse_moved(db, row, user, was_at)
    db.commit()
    db.refresh(row)
    record_audit(db, f"{category}.update", user=user, resource_type=category, resource_id=str(row_id),
                 details={"fields": sorted(payload.model_dump(exclude_unset=True))})
    return _out(row, category)


@router.post("/destinations/{destination_id}/check", response_model=CheckOut, dependencies=[Depends(one_of_few)])
def check_destination(destination_id: UUID, db: Session = Depends(get_db),
                      user: CurrentUser = Depends(require_permission("destinations:update"))) -> CheckOut:
    row, stored = _mine(db, "destination", destination_id, user)
    result = _check(_connector("destination", row.connector_definition.connector_type), connect_settings.unseal(stored))
    row.connection_test_status = "success" if result.ok else "failed"
    row.connection_test_error = None if result.ok else result.message
    row.connection_test_at = datetime.utcnow()
    db.commit()
    return result


# ---------------------------------------------------------------- for the connect service

class RouteOut(BaseModel):
    connection_id: UUID
    dest_connector_type: str
    dest_schema: str
    dest_table: str
    primary_keys: List[str]
    transform_steps: List[Dict[str, Any]]
    column_choice: Optional[Dict[str, Any]] = None
    reload: str = ""  # the last reload asked for on this table of this connection


class TableOut(BaseModel):
    schema_: str = Field(serialization_alias="schema")
    name: str
    keys: List[str]
    cursor_field: str = ""
    routes: List[RouteOut]


class SourceOut(BaseModel):
    source_id: UUID
    connector_type: str
    settings: Dict[str, Any]
    tables: List[TableOut]
    reload: str = ""
    page_pause_ms: int = 0
    slow_page_ms: Optional[int] = None
    decided: str = ""  # changes when somebody decided about a change of a table
    once: bool = False  # nobody follows the changes: every load may begin at a new place
    state: Dict[str, Any] = {}
    epoch: int = 1


class StateIn(BaseModel):
    state: Dict[str, Any]
    epoch: int = Field(ge=1)


SHARED = {webhook_addresses.KIND, "files_s3", "files_gcs", "files_azure", "files_sftp"}


def _key_list(value: Any) -> List[str]:
    return [str(k) for k in value or [] if k] if isinstance(value, (list, dict)) else []


@internal.get("/sources", response_model=List[SourceOut], summary="Every source the connect service reads")
def sources_to_read(leaves_columns_out: bool = False, db: Session = Depends(get_db)) -> List[SourceOut]:
    rows = (db.query(Source).join(Source.connector_definition)
            .filter(Source.is_deleted.is_(False), Source.status.in_(["active", "draft"]),  # draft: its tables were never listed
                    ConnectorDefinition.connector_type.in_(connectors.types("source")))
            .order_by(Source.source_id).all())
    ids = [s.source_id for s in rows]
    states = {s.source_id: s for s in db.query(ConnectorState).filter(ConnectorState.source_id.in_(ids))}
    reloads = capture_loads.reload_tags(db, ids)
    tables: Dict[UUID, Dict[tuple, TableOut]] = {}
    wanted = (db.query(Connection, Stream, Destination)
              .join(Stream, Stream.connection_id == Connection.connection_id)
              .join(Destination, Destination.destination_id == Connection.destination_id)
              .filter(Connection.source_id.in_(ids), Connection.is_deleted.is_(False), Connection.status == "active",
                      Stream.is_enabled.is_(True))
              .order_by(Stream.source_schema_name, Stream.source_table_name, Connection.connection_id)).all()
    choices = capture_columns.applied(db, [stream.stream_id for _, stream, _ in wanted])
    capture_columns.require_applied(choices.values(), leaves_columns_out)
    again = capture_tables.tags(db, [stream.stream_id for _, stream, _ in wanted])
    for conn, stream, dest in wanted:
        schema, name, keys = stream.source_schema_name or "", stream.source_table_name, _key_list(stream.primary_keys)
        table = tables.setdefault(conn.source_id, {}).setdefault(
            (schema, name), TableOut(schema_=schema, name=name, keys=keys, cursor_field=stream.cursor_field or "", routes=[]))
        steps = (stream.transform_overrides or {}).get("transforms") if isinstance(stream.transform_overrides, dict) else None
        table.routes.append(RouteOut(
            connection_id=conn.connection_id, dest_connector_type=dest.connector_definition.connector_type,
            dest_schema=stream.destination_schema_name or (dest.connection_config or {}).get("namespace") or "dw",
            dest_table=stream.destination_table_name or name, primary_keys=keys, transform_steps=steps or [],
            column_choice=capture_columns.for_worker(choices.get(stream.stream_id)), reload=again.get(stream.stream_id, "")))
    out, followed, decided = [], capture_modes.followed(db, ids), capture_holds.tags(db, ids)
    pace = capture_source_settings.all_of(db, ids)
    owners = webhook_addresses.short(db)
    for s in customer_keys.usable(db, rows):
        stored, saved = connect_settings.of(s.config), states.get(s.source_id)
        if stored is not None:
            kind, plain = s.connector_definition.connector_type.lower(), connect_settings.unseal(stored)
            if kind in SHARED:  # one process works for all customers, and gives each a share of its memory
                plain["customer"] = str(s.bank_id or s.source_id)
            out.append(SourceOut(
                source_id=s.source_id, connector_type=kind,
                settings=webhook_addresses.for_service(s, plain, owners) if kind == webhook_addresses.KIND else plain, tables=list(tables.get(s.source_id, {}).values()),
                reload=reloads.get(s.source_id) or "", decided=decided.get(s.source_id, ""),
                page_pause_ms=pace[s.source_id].page_pause_ms if s.source_id in pace else 0, slow_page_ms=pace[s.source_id].slow_page_ms if s.source_id in pace else None,
                once=s.source_id in tables and s.source_id not in followed, state=saved.state if saved else {}, epoch=saved.epoch if saved else 1))
    return out


@internal.get("/sources/{source_id}/state")
def read_state(source_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    saved = db.query(ConnectorState).filter(ConnectorState.source_id == source_id).first()
    return {"state": saved.state if saved else {}, "epoch": saved.epoch if saved else 1}


@internal.put("/sources/{source_id}/state", status_code=status.HTTP_204_NO_CONTENT)
def save_state(source_id: UUID, payload: StateIn, db: Session = Depends(get_db)) -> Response:
    values = {"state": payload.state, "epoch": payload.epoch, "updated_at": text("now()")}
    db.execute(pg_insert(ConnectorState).values(source_id=source_id, **values).on_conflict_do_update(
        index_elements=["source_id"], set_=values, where=ConnectorState.epoch <= payload.epoch))
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


@internal.get("/destinations/{connection_id}", summary="Settings of a connection's destination, secrets included")
def destination_to_write(connection_id: UUID, db: Session = Depends(get_db)) -> Dict[str, Any]:
    conn = db.query(Connection).filter(Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).first()
    if conn is not None:
        rights_gate.require(db, conn)
        customer_keys.require(db, conn.bank_id)
    dest = (db.query(Destination).join(Connection, Connection.destination_id == Destination.destination_id)
            .filter(Connection.connection_id == connection_id, Connection.is_deleted.is_(False)).first())
    stored = connect_settings.of(dest.connection_config) if dest else None
    if stored is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="No such connection to a destination of the connect service")
    return {"connector_type": dest.connector_definition.connector_type.lower(), "settings": connect_settings.unseal(stored)}
