"""Okta and Microsoft Entra as the place that says who is in which group.

The connect service reads a directory that is switched on here and sends what changed
(``platform-go/internal/connect/directory/push.go``). ``for_bundle`` gives it to the policy
service. A directory that could not be read for a while gives nobody any group.
"""
from __future__ import annotations

import asyncio
import logging
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone
from threading import Lock
from typing import Any, Dict, List, Optional, Sequence, Tuple
from uuid import UUID

from fastapi import FastAPI
from sqlalchemy import text
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.database import SessionLocal
from app.models.connector import ConnectorDefinition
from app.models.directory import Directory, DirectoryPerson
from app.models.source_destination import Source
from app.services.platform import access_alerts, connect_settings, privacy_directory

logger = logging.getLogger(__name__)
KINDS = ("okta", "entra")
ALERT = "directory_unreadable"
STALE = timedelta(minutes=15)
SILENT = timedelta(seconds=60)  # a run that gives no sign of life for so long has lost the directory
_cache: Dict[Tuple, Dict[str, List[str]]] = {}
_lock = Lock()


def _now() -> datetime:
    return datetime.now(timezone.utc)


def stale_after(source: Source) -> timedelta:
    """A directory that is read seldom on purpose is not stale between two readings."""
    seconds = (connect_settings.of(source.config) or {}).get("poll_seconds")
    return max(STALE, timedelta(seconds=3 * seconds)) if isinstance(seconds, (int, float)) else STALE


def usable(directory: Directory, source: Source) -> bool:
    return directory.as_of is not None and _now() - directory.as_of <= stale_after(source)


def in_use(db: Session, bank_id: Any = ...) -> List[Tuple[Directory, Source]]:
    """Directories that are switched on, of one customer or of all."""
    query = (db.query(Directory, Source).join(Source, Source.source_id == Directory.source_id)
             .join(Source.connector_definition)
             .filter(Source.is_deleted.is_(False), ConnectorDefinition.connector_type.in_(KINDS)))
    if bank_id is not ...:
        query = query.filter(Source.bank_id.is_(None) if bank_id is None else Source.bank_id == bank_id)
    return query.order_by(Directory.source_id).all()


def for_bundle(db: Session, bank_id: Optional[UUID]) -> Optional[Dict[str, Any]]:
    """Groups of every person by mail address, for the policy service.

    None: no directory is in use, so the groups in a person's token count. Otherwise only these
    count: who is not in here is in no group. Compare only with a verified address of a token.
    """
    used = in_use(db, bank_id)
    if not used:
        return None
    good = [d for d, s in used if usable(d, s)]
    key = tuple((str(d.source_id), d.version) for d in good)
    with _lock:
        people = _cache.get((bank_id, key))
    if people is None:
        people = _people(db, [d.source_id for d in good])
        with _lock:
            for old in [k for k in _cache if k[0] == bank_id]:
                del _cache[old]
            _cache[bank_id, key] = people
    return {"people": people}


def _people(db: Session, source_ids: Sequence[UUID]) -> Dict[str, List[str]]:
    found: Dict[str, set] = {}
    for source_id in source_ids:
        once: Dict[str, Optional[List[str]]] = {}
        for email, groups in db.query(DirectoryPerson.email, DirectoryPerson.groups).filter(DirectoryPerson.source_id == source_id):
            # Two accounts with one address: nobody can say which of them is asking.
            once[email] = None if email in once else groups
        for email, groups in once.items():
            if groups is not None and email:
                found.setdefault(email, set()).update(groups)
    return {email: sorted(groups) for email, groups in sorted(found.items())}


def groups_of(db: Session, source_id: UUID, email: str) -> Optional[List[str]]:
    """What one directory says about one address. None: it does not know it, or knows it twice."""
    rows = db.query(DirectoryPerson.groups).filter(DirectoryPerson.source_id == source_id,
                                                   DirectoryPerson.email == email.strip().lower()).limit(2).all()
    return sorted(rows[0][0]) if len(rows) == 1 else None


# ---------------------------------------------------------------- what the connect service sends. The caller commits.

class Taken(RuntimeError):
    """Another run of the connect service reads this directory."""


def _locked(db: Session, source_id: UUID, run: str) -> Optional[Directory]:
    directory = db.query(Directory).filter(Directory.source_id == source_id).with_for_update().first()
    if directory is not None and directory.reader != run:
        raise Taken()
    return directory


def hold(db: Session, source_id: UUID, run: str) -> Optional[bool]:
    """Whether this run may read and write. Two at once would forget the people that the other one just named.

    None when the directory was switched off.
    """
    directory = db.query(Directory).filter(Directory.source_id == source_id).with_for_update().first()
    if directory is None:
        return None
    if directory.reader not in (None, run) and directory.reader_at is not None and _now() - directory.reader_at < SILENT:
        return False
    directory.reader, directory.reader_at = run, _now()
    return True


def release(db: Session, source_id: UUID, run: str) -> bool:
    directory = _locked(db, source_id, run)
    if directory is None:
        return False
    directory.reader = directory.reader_at = None
    return True


def store(db: Session, source_id: UUID, run: str, gone: Sequence[str], people: Sequence[Dict[str, Any]], mark: Optional[datetime]) -> bool:
    """False when the directory was switched off meanwhile."""
    directory = _locked(db, source_id, run)
    if directory is None:
        return False
    people, erased = privacy_directory.keep_out(db, source_id, people)
    gone, changed = [*gone, *erased], 0
    mine = db.query(DirectoryPerson).filter(DirectoryPerson.source_id == source_id)
    if gone:
        changed += mine.filter(DirectoryPerson.person_id.in_(gone)).delete(synchronize_session=False)
    if people:
        ids = [p["id"] for p in people]
        before = {p.person_id: (p.email, p.groups) for p in mine.filter(DirectoryPerson.person_id.in_(ids))}
        changed += sum(before.get(p["id"]) != (p["email"], p["groups"]) for p in people)
        new = insert(DirectoryPerson).values([{"source_id": source_id, "person_id": p["id"], "email": p["email"],
                                               "groups": p["groups"], "mark": mark} for p in people])
        db.execute(new.on_conflict_do_update(index_elements=["source_id", "person_id"], set_={
            "email": new.excluded.email, "groups": new.excluded.groups, "mark": new.excluded.mark}))
        db.expire_all()
    if changed:
        directory.version = Directory.version + 1
    return True


def done(db: Session, source_id: UUID, run: str, *, mark: datetime, whole: bool, people: int, groups: int, groups_hidden: int,
         worst_seconds: float) -> bool:
    directory = _locked(db, source_id, run)
    if directory is None:
        return False
    if whole and db.query(DirectoryPerson).filter(DirectoryPerson.source_id == source_id, DirectoryPerson.mark != mark).delete(
            synchronize_session=False):
        directory.version = Directory.version + 1
    directory.as_of, directory.people, directory.groups, directory.groups_hidden = mark, people, groups, groups_hidden
    directory.worst_seconds, directory.error, directory.failed_at = worst_seconds, None, None
    access_alerts.close(db, ALERT, str(source_id), "The directory can be read again")
    return True


def failed(db: Session, source_id: UUID, run: str, reason: str) -> bool:
    directory, source = _locked(db, source_id, run), db.get(Source, source_id)
    if directory is None or source is None:
        return False
    directory.error, directory.failed_at = reason[:2000], _now()
    _alert(db, directory, source)
    return True


def _alert(db: Session, directory: Directory, source: Source) -> None:
    ok = usable(directory, source)
    minutes = int(stale_after(source).total_seconds() // 60)
    what = (f"Until {minutes} minutes after the last reading its groups still count as they were. Then nobody is in any of them."
            if ok else "Its groups count for nobody now, so people see less than they should.")
    access_alerts.raise_(
        db, ALERT, str(source.source_id), bank_id=source.bank_id, severity="warning" if ok else "critical",
        title=f"The directory {source.source_name} cannot be read",
        message="\n".join(t for t in (directory.error or "The connect service has sent nothing for a while. Check that it is running.", what) if t),
        context={"source_id": str(source.source_id)})


def look(db: Session) -> None:
    """Regular work: say it when nothing arrives any more, and forget people of deleted sources. Commits."""
    kept = db.query(Source.source_id).filter(Source.is_deleted.is_(False))
    for (source_id,) in db.query(Directory.source_id).filter(Directory.source_id.notin_(kept)).all():
        access_alerts.close(db, ALERT, str(source_id), "The source was deleted")
        db.query(Directory).filter(Directory.source_id == source_id).delete(synchronize_session=False)
    for directory, source in in_use(db):
        begun = directory.as_of or directory.created_at
        if _now() - begun > stale_after(source):
            _alert(db, directory, source)
    db.commit()


# ---------------------------------------------------------------- regular work

def _tick() -> None:
    with SessionLocal() as db:
        # One copy of the control plane looks. The lock ends with the transaction.
        if db.execute(text("select pg_try_advisory_xact_lock(hashtext('directories'))")).scalar():
            look(db)


async def _loop() -> None:
    while True:
        try:
            await asyncio.to_thread(_tick)
        except Exception as exc:  # noqa: BLE001 - try again later, for example while the database is away
            logger.error("Directories were not looked at: %s", type(exc).__name__)
        await asyncio.sleep(60)


def attach(app: FastAPI) -> None:
    """Look at the directories for as long as the application runs."""
    before = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(running: FastAPI):
        async with before(running) as state:
            task = asyncio.create_task(_loop(), name="directories")
            try:
                yield state
            finally:
                task.cancel()

    app.router.lifespan_context = lifespan
