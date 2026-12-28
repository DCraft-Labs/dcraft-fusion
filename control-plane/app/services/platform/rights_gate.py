"""Rows that say nothing about who may read them never become readable for everybody by accident.

A REST API or a webhook sends no rights. A destination for AI search shows such rows to nobody,
unless its setting "Who may see a document" is "everyone". That setting is one click and also
counts for every other source, so for these sources the owner of the source must say it too.
"""
from __future__ import annotations

from typing import Optional

from fastapi import HTTPException, status
from sqlalchemy.orm import Session

from app import connectors
from app.models.connection import Connection
from app.models.source_destination import Destination, Source
from app.services.platform import connect_settings

SWITCH = "everyone_may_read"


def _open(destination: Optional[Destination]) -> bool:
    if destination is None:
        return False
    found = connectors.find("destination", destination.connector_definition.connector_type)
    return bool(found and found.group == "vectors" and (connect_settings.of(destination.connection_config) or {}).get("rights") == "everyone")


def _silent(source: Optional[Source]) -> bool:
    """A source without rights whose owner did not say that everybody may read it."""
    if source is None:
        return False
    found = connectors.find("source", source.connector_definition.connector_type)
    asks = found and any(f.key == SWITCH for f in found.fields)
    return bool(asks and (connect_settings.of(source.config) or {}).get(SWITCH) is not True)


def _refuse(source: Source, destination: Destination) -> None:
    raise HTTPException(status.HTTP_409_CONFLICT, detail=(
        f"{source.source_name} does not say who may read its rows, and {destination.destination_name} would show them to everybody. "
        "Choose another setting for \"Who may see a document\" at the destination, or switch on "
        "\"Everybody may read these rows\" at the source."))


def require(db: Session, connection: Connection) -> None:
    """Before a connection is created, changed or started, and before its settings are handed out."""
    source, destination = db.get(Source, connection.source_id), db.get(Destination, connection.destination_id)
    if _open(destination) and _silent(source):
        _refuse(source, destination)


def require_system(db: Session, row) -> None:
    """The settings of a source or a destination changed: may its running connections go on?"""
    db.flush()
    column = Connection.source_id == row.source_id if isinstance(row, Source) else Connection.destination_id == row.destination_id
    for connection in db.query(Connection).filter(column, Connection.is_deleted.is_(False), Connection.status == "active"):
        require(db, connection)
