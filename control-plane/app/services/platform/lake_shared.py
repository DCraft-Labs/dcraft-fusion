"""Tells people when two connections write one lake table. New ones are refused (``connect_tables.refuse_shared``);
those that run already go on, because stopping them would lose more than it saves."""
from __future__ import annotations

import logging
import time
from collections import defaultdict
from typing import Dict, List, Set, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connection import Connection, Stream
from app.models.source_destination import Destination
from app.models.system import Alert
from app.services.platform import connect_tables, lake_place
from app.services.platform.upkeep_destinations import is_lake

log = logging.getLogger(__name__)
KIND = "lake_table_shared"
_EVERY = 600.0
_last = 0.0


def look_now_and_then(db: Session) -> None:
    """``lakeops`` asks about once a minute. A failure here must not stop the upkeep."""
    global _last
    if _last and time.monotonic() - _last < _EVERY:
        return
    _last = time.monotonic()
    try:
        look(db)
        db.commit()
    except Exception as exc:
        db.rollback()
        log.error("could not look for lake tables with two writers: %s", type(exc).__name__)


def look(db: Session) -> None:
    """Opens and closes the alerts. The caller commits."""
    filled: Dict[str, List[Tuple[Connection, Destination]]] = defaultdict(list)
    for stream, conn, dest in (db.query(Stream, Connection, Destination).join(Connection, Connection.connection_id == Stream.connection_id)
                               .join(Destination, Destination.destination_id == Connection.destination_id)
                               .filter(Connection.is_deleted.is_(False), Connection.status != "draft", Stream.is_enabled.is_(True))):
        if is_lake(dest):
            filled[connect_tables.ref_of(stream, dest)].append((conn, dest))
    places = {}
    shared: Dict[UUID, Dict[str, Set[str]]] = defaultdict(lambda: defaultdict(set))
    conns: Dict[UUID, Connection] = {}
    for ref, writers in filled.items():
        if len({c.connection_id for c, _ in writers}) < 2:
            continue
        for _, dest in writers:
            places.setdefault(dest.destination_id, lake_place.of(dest))
        for conn, dest in writers:
            for other, home in writers:
                if other.connection_id != conn.connection_id and (dest.destination_id == home.destination_id or
                                                                  lake_place.same(places[dest.destination_id], places[home.destination_id])):
                    conns[conn.connection_id] = conn
                    ours = (other.bank_id, other.sub_tenant_id) == (conn.bank_id, conn.sub_tenant_id)
                    shared[conn.connection_id][ref].add(f"the connection '{other.connection_name}'" if ours else "")
    for conn_id, refs in shared.items():
        # A writer of another customer is not named, and not told apart from another program.
        told = "; ".join(f"{ref} ({', '.join(sorted(n for n in names if n) or ['not by a connection of yours'])})" for ref, names in sorted(refs.items())[:20])
        connect_tables.alert(db, conns[conn_id], KIND, "warning", "Something else writes to the same lake tables",
                             f"These tables are also written from elsewhere: {told}. Rows with the same key overwrite each other, and a reload cannot "
                             "remove rows that are gone at the source. Choose another schema or table name for one of the two.")
    over = db.query(Connection).join(Alert, Alert.connection_id == Connection.connection_id).filter(Alert.alert_type == KIND, Alert.resolved.is_(False))
    for conn in over.distinct():
        if conn.connection_id not in shared:
            connect_tables.alert(db, conn, KIND, "", "", None)
