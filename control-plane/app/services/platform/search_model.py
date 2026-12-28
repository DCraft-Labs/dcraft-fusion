"""Changing the embedding model of a vector store without a gap.

1. ``start``: from now on everything is written twice, to the copy that is searched and to a
   second one with the new model. Some minutes later the tables are loaded again, which fills it.
2. ``compare`` counts what the second copy does not have yet. The test questions are asked in both (search_quality.py).
3. ``switch``: the two change places. The other one is still written, so this can be undone.
4. ``end``: the copy that is not searched is no longer written, and is removed.

The search uses one copy at a time, and each copy holds embeddings of one model only.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID, uuid4

from sqlalchemy.orm import Session

from app import connectors
from app.models.connection import Connection
from app.models.platform import PlatformJob
from app.models.search import SearchModelChange
from app.models.source_destination import Destination
from app.services.platform import capture_loads, connect_settings, evidence, residency_gate, search_collections, search_jobs, search_quality

# The settings that each copy has for itself (perCopy in platform-go/internal/connect/vectors/copies.go).
PER_COPY = ("copy", "index", "embed_url", "embed_region", "embed_auth", "embed_api_key", "embed_model", "embed_dimensions",
            "embed_send_dimensions", "metric", "piece_size", "piece_overlap", "word_forms")
# The connect service looks for changed settings every minute, between two batches.
SETTLES = timedelta(minutes=3)
# Searches and batches with the old settings must have ended by then.
REMOVES = timedelta(minutes=10)


class Refused(RuntimeError):
    """This step is not possible now. The text is meant for a person."""


def _now() -> datetime:
    return datetime.now(timezone.utc)


def open_change(db: Session, destination_id: UUID) -> Optional[SearchModelChange]:
    return db.query(SearchModelChange).filter(SearchModelChange.destination_id == destination_id,
                                              SearchModelChange.ended_at.is_(None)).first()


def locked(db: Session, destination: Destination) -> Dict[str, Any]:
    """The stored settings, while nobody else changes them."""
    row = (db.query(Destination).filter(Destination.destination_id == destination.destination_id)
           .populate_existing().with_for_update(of=Destination).one())
    return dict(connect_settings.of(row.connection_config) or {})


def _store(destination: Destination, settings: Dict[str, Any]) -> None:
    destination.connection_config = {**destination.connection_config, connect_settings.KEY: settings}


def _note(db: Session, destination: Destination, actor: str, step: str, change: SearchModelChange, **more: Any) -> None:
    evidence.append(db, bank_id=destination.bank_id, actor=actor, kind=f"search.model.{step}", subject=str(destination.destination_id),
                    body={"old_model": change.old_model, "new_model": change.new_model, **more})


def writers(db: Session, destination: Destination) -> List[Connection]:
    return (db.query(Connection).filter(Connection.destination_id == destination.destination_id, Connection.is_deleted.is_(False),
                                        Connection.status == "active").order_by(Connection.connection_name).all())


def reloads(db: Session, destination: Destination) -> List[Dict[str, Any]]:
    """The connections that are loaded again: a source is read once for all its connections."""
    out: Dict[UUID, Dict[str, Any]] = {}
    for c in writers(db, destination):
        by_hand = not capture_loads.loaded_by_capture(c)
        for one in [c] if by_hand else capture_loads.reloaded_together(db, c.source_id):
            out.setdefault(one.connection_id, {"id": str(one.connection_id), "name": one.connection_name, "by_hand": by_hand})
    return list(out.values())


def second_copy(connector: connectors.Connector, stored: Dict[str, Any], given: Dict[str, Any]) -> Dict[str, Any]:
    """The settings with a second copy for the new model, ready to store."""
    plain = connect_settings.unseal(stored)
    same_server = given.get("embed_url") == plain.get("embed_url") and (given.get("embed_auth") or "bearer") == (plain.get("embed_auth") or "bearer")
    if given.get("embed_api_key") in (None, "", connect_settings.HIDDEN):
        # The saved key goes only to the server that it was entered for.
        given = {**given, "embed_api_key": plain.get("embed_api_key") if same_server else None}
    known = {f.key for f in connector.fields}
    new = {f"next_{k}": v for k, v in given.items() if v is not None and f"next_{k}" in known}
    # Nothing is taken over from "before": the plain values are all here, and no address of the store changes.
    return connect_settings.seal(connector, {**plain, **new, "change_model": True, "next_copy": uuid4().hex[:8]})


def swapped(stored: Dict[str, Any]) -> Dict[str, Any]:
    """The two copies change places, each with its own server and key."""
    out = {k: v for k, v in stored.items() if k not in PER_COPY and not k.startswith("next_")}
    for key in PER_COPY:
        now, following = stored.get(key), stored.get(f"next_{key}")
        if key == "index" and following is None:
            following = now  # one index holds both
        if following is not None:
            out[key] = following
        if now is not None:
            out[f"next_{key}"] = now
    return out


def ended(stored: Dict[str, Any]) -> Dict[str, Any]:
    return {**{k: v for k, v in stored.items() if not k.startswith("next_")}, "change_model": False}


def start(db: Session, destination: Destination, given: Dict[str, Any], actor: str, user_id: Optional[UUID]) -> SearchModelChange:
    connector = connectors.find("destination", search_collections.kind_of(destination))
    stored = locked(db, destination)
    if stored.get("change_model") or open_change(db, destination.destination_id):
        raise Refused("The model of this store is being changed already. End that first.")
    if not writers(db, destination):
        raise Refused("No running connection writes into this store. Start one first: loading its tables again fills the second copy.")
    new = second_copy(connector, stored, given)
    if given.get("switch_itself") and not search_quality.asked_collections(db, destination):
        raise Refused("To switch by itself, a collection of this store needs test questions. Without them nobody knows whether the answers get worse.")
    connect_settings.check(connector, connect_settings.unseal(new))
    _store(destination, new)
    residency_gate.require_destination(db, destination)
    change = SearchModelChange(destination_id=destination.destination_id, bank_id=destination.bank_id, created_by=user_id,
                               old_model=stored.get("embed_model") or "", new_model=new["next_embed_model"],
                               old_copy=stored.get("copy") or "", new_copy=new["next_copy"], switch_itself=bool(given.get("switch_itself")), connections=reloads(db, destination))
    db.add(change)
    db.flush()
    search_jobs.reload(db, destination, change.change_id, SETTLES)
    _note(db, destination, actor, "started", change)
    return change


def load(db: Session, job: PlatformJob) -> Dict[str, Any]:
    """Asks for the tables again. Runs as a job, some minutes after the start."""
    change = db.query(SearchModelChange).filter(SearchModelChange.change_id == UUID(job.payload["change_id"])).with_for_update().first()
    destination = search_collections.destination_of(db, job.destination_id)
    if change is None or change.ended_at is not None or destination is None:
        raise search_jobs.Gone("The change of the model has ended")
    if change.reloaded_at is None:
        change.connections = reloads(db, destination)
        for source_id in {c.source_id for c in writers(db, destination) if capture_loads.loaded_by_capture(c)}:
            capture_loads.request_reload(db, source_id, change.created_by)
        change.reloaded_at = _now()
    return {"connections": len(change.connections), "by_hand": sum(1 for c in change.connections if c["by_hand"])}


def load_again(db: Session, destination: Destination, actor: str) -> SearchModelChange:
    change = _open(db, destination)
    change.reloaded_at = None
    if search_jobs.reload(db, destination, change.change_id, timedelta(0) if _now() - change.created_at > SETTLES else SETTLES):
        _note(db, destination, actor, "loaded_again", change)
    return change


def _open(db: Session, destination: Destination) -> SearchModelChange:
    change = open_change(db, destination.destination_id)
    if change is None:
        raise Refused("The model of this store is not being changed.")
    return change


def tables(db: Session, destination: Destination) -> List[search_collections.Table]:
    return [t for t in search_collections.tables_of(db, [destination])[destination.destination_id] if not t.helper and t.connections]


def compare(db: Session, destination: Destination) -> int:
    _open(db, destination)
    return sum(1 for t in tables(db, destination) if search_jobs.count(db, destination, t.schema, t.table))


def missing(db: Session, destination: Destination, change: SearchModelChange) -> List[str]:
    """What speaks against using the other copy now, one line each. Going back needs no test questions."""
    out = missing_documents(db, destination, change)
    return out if out or change.switched_at is not None else search_quality.against(db, destination)


def missing_documents(db: Session, destination: Destination, change: SearchModelChange) -> List[str]:
    if change.reloaded_at is None:
        return ["The tables were not loaded again yet, so the second copy is not full."]
    out = [f'The connection "{c.connection_name}" is still loading.' for c in writers(db, destination) if not c.initial_load_completed]
    since = max(change.reloaded_at, change.switched_at or change.reloaded_at)
    for t in tables(db, destination):
        name = f"{t.schema}.{t.table}"
        last = next((j for j in search_jobs.counts(db, destination.destination_id, t.schema, t.table)), None)
        if last is None or last.created_at < since or last.status in ("queued", "running"):
            out.append(f"{name}: not compared yet.")
        elif last.status != "succeeded" or "difference" not in (last.result or {}):
            out.append(f"{name}: comparing failed. {last.error or ''}".strip())
        else:
            diff = last.result["difference"]
            if diff["missing"] or diff["rights"]:
                out.append(f"{name}: {diff['missing']} documents are not in the second copy, and {diff['rights']} have other rights there.")
    return out


def switch(db: Session, destination: Destination, anyway: bool, actor: str) -> SearchModelChange:
    stored = locked(db, destination)
    change = _open(db, destination)
    against = missing(db, destination, change)
    if against and not anyway:
        raise Refused(" ".join(against))
    _store(destination, swapped(stored))
    back = change.switched_at is not None
    change.switched_at = None if back else _now()
    search_quality.closed(db, change, "A person decided" if actor != "system" else "The new index is in use")
    _note(db, destination, actor, "switched_back" if back else "switched", change, open_points=len(against))
    return change


def end(db: Session, destination: Destination, actor: str) -> SearchModelChange:
    stored = locked(db, destination)
    change = _open(db, destination)
    _store(destination, ended(stored))
    change.ended_at = _now()
    search_quality.closed(db, change, "The change has ended")
    db.query(PlatformJob).filter(PlatformJob.kind == search_jobs.RELOAD, PlatformJob.status == "queued",
                                 PlatformJob.destination_id == destination.destination_id).update(
        {"status": "cancelled", "finished_at": _now()}, synchronize_session=False)
    places = [[t.schema, t.table] for t in search_collections.tables_of(db, [destination])[destination.destination_id]]
    search_jobs.remove(db, destination, stored.get("next_copy") or "", stored.get("next_index") or "", places, REMOVES)
    _note(db, destination, actor, "ended" if change.switched_at else "cancelled", change)
    return change
