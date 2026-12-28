"""Test questions guard a change of the index: they are asked in both copies, and a worse answer keeps the old one.

``tick`` runs every minute. While a change is open it compares the copies when the tables were loaded
again, asks the test questions when the second copy is complete, and switches when a person wanted that.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Tuple

from sqlalchemy.orm import Session

from app.models.platform import PlatformJob
from app.models.search import SearchCollection, SearchModelChange, SearchQuestion
from app.models.source_destination import Destination
from app.services.platform import access_alerts, search_collections, search_jobs

logger = logging.getLogger(__name__)
WAITS = "search_change_waits"
# The place of the first right document may move this much on average. It is 1 for the first place, 0.5 for the second.
PLACE_MAY_FALL = 0.05
AGAIN = timedelta(minutes=10)  # comparing reads both copies, so not more often
TOO_LONG = timedelta(hours=24)


def worse(result: Dict[str, Any]) -> Optional[str]:
    """What got worse with the second copy, or None. The result is of one run of both copies."""
    now, following = result.get("now") or {}, result.get("next") or {}
    if following.get("questions") != now.get("questions"):
        return "the two copies were not asked the same questions"
    for key, what in (("found", "questions are answered"), ("found_documents", "expected documents are found")):
        if following[key] < now[key]:
            return f"only {following[key]} instead of {now[key]} {what}"
    if following["mean_reciprocal_rank"] < now["mean_reciprocal_rank"] - PLACE_MAY_FALL:
        return "the right documents come later in the answers"
    return None


def asked_collections(db: Session, destination: Destination) -> List[SearchCollection]:
    """The collections of a store that have test questions."""
    return (db.query(SearchCollection).filter(SearchCollection.destination_id == destination.destination_id,
                                              db.query(SearchQuestion).filter(SearchQuestion.collection_id == SearchCollection.collection_id).exists())
            .order_by(SearchCollection.name).all())


def last_run(db: Session, row: SearchCollection) -> Optional[PlatformJob]:
    return next(iter(search_jobs.latest(db, search_jobs.QUALITY, collection_id=str(row.collection_id))), None)


def _compared(db: Session, row: SearchCollection) -> Optional[PlatformJob]:
    return next(iter(search_jobs.counts(db, row.destination_id, row.dest_schema, row.dest_table)), None)


def against(db: Session, destination: Destination) -> List[str]:
    """What the test questions say against the second copy, one line per collection."""
    return [line for line, _ in _answers(db, destination)]


def _answers(db: Session, destination: Destination) -> List[Tuple[str, bool]]:
    """Each line, and whether it is an answer. False: the questions were not asked yet."""
    out = []
    for row in asked_collections(db, destination):
        run, compared = last_run(db, row), _compared(db, row)
        if run is None or compared is None or run.created_at < compared.created_at or run.status in ("queued", "running"):
            out.append((f"{row.name}: the test questions were not asked in both copies yet.", False))
        elif run.status != "succeeded" or "next" not in (run.result or {}):
            out.append((f"{row.name}: the test questions could not be asked. {run.error or ''}".strip(), True))
        elif bad := worse(run.result):
            out.append((f"{row.name}: the second copy answers worse: {bad}.", True))
    return out


def _old(job: Optional[PlatformJob], than: datetime) -> bool:
    return job is None or job.status not in ("queued", "running") and job.created_at < than


def advance(db: Session, destination: Destination, change: SearchModelChange) -> None:
    """Takes the next step of one change, if there is one."""
    from app.services.platform import search_model

    now, key = datetime.now(timezone.utc), str(change.change_id)
    if change.reloaded_at is None:
        reload = next(iter(search_jobs.latest(db, search_jobs.RELOAD, change_id=key)), None)
        if reload is not None and reload.status == "failed":
            _wait(db, destination, change, ["The tables could not be loaded again."])
        return
    if change.switched_at is not None or any(not c.initial_load_completed for c in search_model.writers(db, destination)):
        return
    since, open_tables = change.reloaded_at, search_model.missing_documents(db, destination, change)
    if open_tables:
        failed = False
        for t in search_model.tables(db, destination):
            last = next(iter(search_jobs.counts(db, destination.destination_id, t.schema, t.table)), None)
            failed = failed or last is not None and last.created_at >= since and last.status == "failed"
            if _old(last, max(since, now - AGAIN)):
                search_jobs.count(db, destination, t.schema, t.table)
        if failed or now - since > TOO_LONG:
            _wait(db, destination, change, open_tables)
        return
    for row in asked_collections(db, destination):
        run, compared = last_run(db, row), _compared(db, row)
        if compared is not None and _old(run, compared.created_at) or run is not None and run.status == "failed" and _old(run, now - AGAIN):
            search_jobs.quality(db, row)
    left = _answers(db, destination)
    if not left:
        access_alerts.close(db, WAITS, key, "Nothing speaks against the second copy any more")
        if change.switch_itself:
            search_model.switch(db, destination, False, "system")
    elif said := [line for line, answered in left if answered]:
        _wait(db, destination, change, said)


def _wait(db: Session, destination: Destination, change: SearchModelChange, lines: List[str]) -> None:
    access_alerts.raise_(db, WAITS, str(change.change_id), bank_id=destination.bank_id, severity="warning",
                         title=f"The new index of {destination.destination_name} is not in use",
                         message=" ".join(lines) + " Searches go on with the old one. A person can look at the page of this store under AI search.",
                         context={"destination_id": str(destination.destination_id)})


def closed(db: Session, change: SearchModelChange, remark: str) -> None:
    access_alerts.close(db, WAITS, str(change.change_id), remark)


def tick(db: Session) -> None:
    for (change_id,) in db.query(SearchModelChange.change_id).filter(SearchModelChange.ended_at.is_(None)).all():
        change = db.get(SearchModelChange, change_id)
        destination = search_collections.destination_of(db, change.destination_id)
        if destination is None or change.ended_at is not None:
            continue
        try:
            advance(db, destination, change)
            db.commit()
        except Exception as exc:  # noqa: BLE001 - the other stores must go on; its text may hold settings
            db.rollback()
            logger.error("AI search: a change of an index could not go on (%s)", type(exc).__name__)
