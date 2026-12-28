"""Documents that the writer of a vector store held back, because their text may give orders to a language model.

``platform-go/internal/connect/vectors/held.go`` does the check. The change waits as a letter
(``connect_letters.py``) and nothing of the document is in the store. A person who lets it through adds
the sum of its text to the settings of the store. The letter is sent again a little later, when the
writer has read them.
"""
from __future__ import annotations

import json
import re
from typing import Any, Dict, List, NamedTuple, Optional
from uuid import UUID

import httpx
from redis.exceptions import RedisError
from sqlalchemy.orm import Session, joinedload

from app.config import settings
from app.models.connection import Connection
from app.models.platform import PlatformJob, TableSchema
from app.models.source_destination import Destination
from app.services.platform import access_alerts, connect_letters, connect_settings, evidence, search_collections, search_jobs, search_model
from app.services.platform.upkeep_dead_letters import CannotReplay, _redis

SAYS = "Held back for a person to look at: "  # HeldSays in held.go
WAITS = "search_document_held"
MOST_ALLOWED = 2000
MOST_LISTED = 500
_SUM = re.compile(r"\(text ([0-9a-f]{24})\)")
_WHY = re.compile(re.escape(SAYS) + r"(.*?)\. See AI search")


class NotShown(RuntimeError):
    """The document cannot be shown. The text is meant for a person."""


class Held(NamedTuple):
    letter: str
    table_ref: str
    at: str
    why: str
    sums: List[str]


def on(destination: Destination) -> bool:
    return bool((connect_settings.of(destination.connection_config) or {}).get("hold_instructions"))


def of_connection(connection_id: UUID) -> List[Held]:
    """The oldest first. Raises RedisError."""
    out, after = [], None
    while len(out) < MOST_LISTED:
        page = connect_letters.listed(connection_id, None, None, after, MOST_LISTED)
        for x in page:
            if SAYS in x["reason"] and x["usable"]:
                why = _WHY.search(x["reason"])
                out.append(Held(x["id"], x["table_ref"] or "", x["at"], why.group(1) if why else "", _SUM.findall(x["reason"])))
        if len(page) < MOST_LISTED:
            break
        after = page[-1]["id"]
    return out[:MOST_LISTED]


def find(connection_id: UUID, letter: str) -> Optional[Held]:
    return next((h for h in of_connection(connection_id) if h.letter == letter), None)


def look(db: Session, destination: Destination, connection: Connection, held: Held) -> Dict[str, Any]:
    """The suspicious passages. They quote the document: never store or log them."""
    with _redis() as client:
        found = client.xrange(connect_letters.dead_key(connection.connection_id), min=held.letter, max=held.letter)
    if not found:
        raise NotShown("This document no longer waits")
    task = json.loads(found[0][1]["task"])
    event = task["events"][-1]
    schema = db.query(TableSchema).filter(TableSchema.schema_id == task.get("schema_id"), TableSchema.connection_id == connection.connection_id).first()
    if schema is None or not event.get("after"):
        raise NotShown("The columns of this document are no longer known. Keep it out, and load the table again.")
    keys = task.get("primary_keys") or []
    # The steps of the connection may hide columns, so they run before anybody sees something.
    made = connect_settings.ask("/v1/preview", {"columns": schema.columns, "keys": keys, "steps": task.get("transform_steps") or [], "rows": [event["after"]]})
    row = (made.get("rows") or [{}])[0].get("after")
    if made.get("refused") or row is None:
        raise NotShown("The steps of the connection no longer fit this document")
    stored = connect_settings.of(destination.connection_config) or {}
    judged = _judge({"settings": {k: stored[k] for k in ("text_columns", "keep_columns", "replace_personal") if stored.get(k)},
                     "schema": task["dest_schema"], "table": task["dest_table"], "keys": keys, "columns": made["columns"], "row": row})
    return {"document": " / ".join(str(row.get(k, "")) for k in keys), "passages": judged["passages"]}


def _judge(asked: Dict[str, Any]) -> Dict[str, Any]:
    try:
        answer = httpx.post(f"{settings.SEARCH_URL.rstrip('/')}/internal/held", json=asked, timeout=45.0,
                            headers={"X-Worker-Token": settings.WORKER_SHARED_SECRET})
        out = answer.json()
    except (httpx.HTTPError, ValueError) as exc:
        raise connect_settings.Unavailable("The search service did not answer. Check that it is running.") from exc
    if answer.status_code != 200:
        raise NotShown("The search service could not read this document again")
    return out


def pending(db: Session, connection_ids: List[UUID]) -> set:
    """Letters that a person let through and that are sent again soon."""
    rows = db.query(PlatformJob.payload).filter(PlatformJob.kind == search_jobs.RELEASE, PlatformJob.status.in_(("queued", "running")),
                                                PlatformJob.connection_id.in_(connection_ids))
    return {(p["connection_id"], p["letter"]) for (p,) in rows}


def release(db: Session, destination: Destination, connection: Connection, held: Held, actor: str) -> None:
    """Joins the caller's transaction. Exactly this text may be stored from now on."""
    stored = search_model.locked(db, destination)
    known = [s for s in (stored.get("instructions_allowed") or "").split(",") if s]
    more = [s for s in held.sums if s not in known]
    if len(known) + len(more) > MOST_ALLOWED:
        raise search_model.Refused(f"{MOST_ALLOWED} texts were let through already. Switch the check off for this store if it does not fit your documents.")
    destination.connection_config = {**destination.connection_config,
                                     connect_settings.KEY: {**stored, "instructions_allowed": ",".join(known + more)}}
    if search_jobs.release(db, destination, connection, held.letter, search_model.SETTLES) is None:
        raise search_model.Refused("This document was let through already. It is stored in a few minutes.")
    _note(db, destination, connection, held, actor, "let_through")


def keep_out(db: Session, destination: Destination, connection: Connection, held: Held, actor: str) -> None:
    """Commits first: throwing the letter away cannot be undone."""
    _note(db, destination, connection, held, actor, "kept_out")
    db.commit()
    connect_letters.discard(connection.connection_id, None, None, held.letter)


def _note(db: Session, destination: Destination, connection: Connection, held: Held, actor: str, what: str) -> None:
    evidence.append(db, bank_id=destination.bank_id, actor=actor, kind=f"search.held.{what}", subject=str(destination.destination_id),
                    body={"connection_id": str(connection.connection_id), "letter": held.letter, "table_ref": held.table_ref, "why": held.why, "texts": held.sums})


def send_again(job: PlatformJob) -> Dict[str, int]:
    """For the running job. The writer checks the document once more, and stores it when its text is still the same."""
    try:
        return connect_letters.replay(UUID(job.payload["connection_id"]), "connect", None, None, job.payload["letter"], False)
    except CannotReplay as exc:
        raise search_jobs.Gone(str(exc)) from exc


def connections(db: Session, destination: Destination) -> List[Connection]:
    return (db.query(Connection).filter(Connection.destination_id == destination.destination_id, Connection.is_deleted.is_(False))
            .order_by(Connection.connection_name).all())


def tick(db: Session) -> None:
    """One alert per store while documents wait."""
    rows = db.query(Destination).options(joinedload(Destination.connector_definition)).filter(
        Destination.is_deleted.is_(False), Destination.connection_config[connect_settings.KEY]["hold_instructions"].astext == "true").all()
    for d in rows:
        if not search_collections.is_vector_store(d):
            continue
        key, waiting = str(d.destination_id), 0
        try:
            for c in connections(db, d):
                left = pending(db, [c.connection_id])
                waiting += sum((str(c.connection_id), h.letter) not in left for h in of_connection(c.connection_id))
        except RedisError:
            continue
        if waiting:
            access_alerts.raise_(db, WAITS, key, bank_id=d.bank_id, severity="warning",
                                 title=f"{waiting} document{'s' * (waiting != 1)} for {d.destination_name} wait{'s' * (waiting == 1)} for a person",
                                 message="Their text may give orders to a language model, so they are not stored and nobody finds them. Look at them under AI search, Held documents.",
                                 context={"destination_id": key, "waiting": waiting})
        else:
            access_alerts.close(db, WAITS, key, "No document waits any more")
    db.commit()
