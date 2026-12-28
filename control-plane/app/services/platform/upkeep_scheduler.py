"""Decides which upkeep a table needs and queues it. ``lakeops`` calls ``queue_due`` about once a minute.

Only tables with a rule (``table_rules``) are looked after, and only for customers whose upkeep
module is on. Tables without one only get a guard: when they have very many versions, the oldest go, because
every commit writes the list of all versions again. The cost module needs fresh sizes of every table, so where it is on, all lake tables
are measured, which reads metadata only. Several callers at once are fine: a job's ``dedupe_key`` lets it be queued once.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Set, Tuple
from uuid import UUID

from pydantic import ValidationError
from sqlalchemy import func
from sqlalchemy.orm import Session

from app.models.platform import ColumnTag, LakeTableStat, ModuleSetting, PlatformJob, TableRule
from app.models.source_destination import Destination
from app.schemas.platform import UpkeepSettings
from app.services.platform import jobs, upkeep_catalogs as catalogs, upkeep_cold as cold, upkeep_copies, upkeep_destinations as destinations
from app.services.platform import upkeep_facts as facts, upkeep_history as history, upkeep_retention as retention

log = logging.getLogger(__name__)

MEASURE_EVERY = timedelta(days=6)  # at the latest: cost estimates do not trust numbers older than 7 days
DAILY = timedelta(days=1)
CROWDED_EVERY = timedelta(minutes=15)  # a table near its limit of versions: a busy one makes over 5,000 an hour
ORPHANS_EVERY = timedelta(days=7)
GUARD_DAYS = 3650  # the guard goes by number, not by age

SMALL_FILES = (5, 1000)  # needs work from, bad from
DELETE_FILES = (100, 1000)
SNAPSHOTS = (10_000, 50_000)


def settings_of(rule: Optional[TableRule]) -> Optional[UpkeepSettings]:
    if rule is None:
        return None
    try:
        return UpkeepSettings(**(rule.upkeep or {}))
    except ValidationError:
        log.warning("table rule %s has upkeep settings that cannot be read", rule.table_rule_id)
        return None


def assess(stat: Optional[LakeTableStat]) -> Tuple[Optional[str], List[str]]:
    """``(health, reasons)`` from a table's latest numbers. ``(None, [])`` when never measured."""
    if stat is None:
        return None, []
    checks = (
        (stat.small_files or 0, SMALL_FILES, "{n} small files could be merged"),
        (stat.delete_files or 0, DELETE_FILES, "{n} delete files slow down every read"),
        (stat.snapshots or 0, SNAPSHOTS, "{n} versions are kept, which slows down every commit. Set a lower limit"),
    )
    health, reasons = "good", []
    for n, (work, bad), text in checks:
        if n < work:
            continue
        reasons.append(text.format(n=f"{n:,}"))
        health = "bad" if n >= bad or health == "bad" else "needs_work"
    return health, reasons


def lake_of(dest: Optional[Destination], bank_id: Optional[UUID]) -> Dict[str, Any]:
    """The destination's catalog and highest format. Refuses another customer's destination, because
    a rule may name any id. No secrets in the result."""
    if dest is None or dest.is_deleted or dest.bank_id != bank_id:
        raise destinations.Unsupported("the table's destination was not found")
    found = destinations.settings_of(dest)
    return {"catalog": found["catalog"], "max_format_version": found["max_format_version"]}


def _payload(db: Session, bank_id: Optional[UUID], table_ref: str, settings: UpkeepSettings,
             destination_id: Optional[UUID]) -> Dict[str, Any]:
    """``plain_columns`` are the columns a person tagged ``none``: only their partition values may be
    stored, besides dates and times."""
    plain = db.query(ColumnTag.column_name).filter(
        ColumnTag.bank_id.is_(None) if bank_id is None else ColumnTag.bank_id == bank_id,
        ColumnTag.table_ref == table_ref, ColumnTag.tag == "none", ColumnTag.set_by == "person",
        ColumnTag.confirmed.is_(True))
    known = facts.find(db, bank_id, destination_id, table_ref) if settings.sort_by else None
    return {**settings.model_dump(include={"target_file_mb", "keep_snapshots", "keep_days", "max_snapshots", "sort_by"}),
            "cold_before_seq": facts.cold_before(known.positions, datetime.now(timezone.utc)) if known else 0,
            "plain_columns": sorted(name for (name,) in plain)}


def enqueue(db: Session, *, kind: str, bank_id: Optional[UUID], table_ref: str, place: Dict[str, Any],
            settings: UpkeepSettings, priority: int = 100, more: Optional[Dict[str, Any]] = None) -> Optional[PlatformJob]:
    return jobs.enqueue(db, module="upkeep", kind=kind, bank_id=bank_id, table_ref=table_ref,
                        connection_id=place["connection_id"], destination_id=place["destination_id"],
                        payload={**_payload(db, bank_id, table_ref, settings, place["destination_id"]), **(more or {})},
                        priority=priority, lock_as=place.get("lock_as"),
                        dedupe_key=_key(kind, place["destination_id"], table_ref))


def _key(kind: str, destination_id: Any, table_ref: str) -> str:
    return f"upkeep:{kind}:{destination_id}:{table_ref}"


def _due(settings: Optional[UpkeepSettings], stat: Optional[LakeTableStat], last: Dict[str, datetime],
         compacted: Dict[str, Any], now: datetime, *, catalog: str = "rest", guard: int = 0) -> List[str]:
    """Kinds of work that are due, from the last end of each kind (failed ones too, so they wait as well).
    ``compacted`` is the result of the last good compaction. Without settings the table is only measured, and
    ``guard``, when given, limits the number of its versions."""
    # Nessie's table metadata lists one version only, however many there are.
    limit = 0 if catalog == "nessie" else settings.max_snapshots if settings else guard
    every = timedelta(minutes=settings.interval_minutes) if settings else DAILY if guard else MEASURE_EVERY
    if stat is not None and limit and (stat.snapshots or 0) > limit / 2:
        every_measure = min(every, CROWDED_EVERY)
    else:
        every_measure = min(every, MEASURE_EVERY)

    def waited(kind: str, period: timedelta) -> bool:
        return kind not in last or now - last[kind] >= period

    again = min(every_measure, DAILY)  # after a measurement that failed
    if stat is None:
        return ["measure"] if waited("measure", again) else []
    out = []
    if now - stat.measured_at >= every_measure and waited("measure", again):
        out.append("measure")
    crowded = bool(limit) and (stat.snapshots or 0) > limit and waited("expire", CROWDED_EVERY)
    if settings is None:
        return out + ["expire"] if crowded else out
    written = str(stat.snapshot_id) != compacted.get("snapshot_id")
    untidy = written and ((stat.small_files or 0) > 0 or (stat.delete_files or 0) > 0)
    if (untidy or compacted.get("more")) and waited("compact", every):
        out.append("compact")
    elif settings.sort_by and written and waited("compact", DAILY):  # partitions may have become quiet since
        out.append("compact")
    old = catalog == "nessie" or (stat.snapshots or 0) > settings.keep_snapshots
    if crowded or (old and waited("expire", DAILY)):
        out.append("expire")
    if waited("remove_orphans", ORPHANS_EVERY):
        out.append("remove_orphans")
    if waited("waste", DAILY):
        out.append("waste")
    return out


def queue_due(db: Session) -> int:
    """Queue what is due for every customer. Commits. Returns the number of new jobs."""
    banks: Dict[Optional[UUID], Set[str]] = {}
    for bank_id, module in (db.query(ModuleSetting.bank_id, ModuleSetting.module)
                            .filter(ModuleSetting.module.in_(("upkeep", "cost")), ModuleSetting.enabled.is_(True))):
        banks.setdefault(bank_id, set()).add(module)
    queued = 0
    for bank_id, modules in banks.items():
        try:
            queued += _queue_bank(db, bank_id, modules)
            if "upkeep" in modules:
                queued += _queue_cold(db, bank_id)
            db.commit()
        except Exception:  # one customer's bad data must not stop the others
            db.rollback()
            log.exception("could not queue upkeep for customer %s", bank_id)
    return queued + history.queue(db)


def _queue_bank(db: Session, bank_id: Optional[UUID], modules: Set[str]) -> int:
    def mine(model):
        return model.bank_id.is_(None) if bank_id is None else model.bank_id == bank_id

    known = destinations.lake_tables(db, bank_id)
    guard = facts.options(db, bank_id)["guard_snapshots"] if "upkeep" in modules else 0
    tables: Dict[str, Optional[TableRule]] = {ref: None for ref in known} if "cost" in modules or guard else {}
    tables.update((rule.table_ref, rule) for rule in db.query(TableRule).filter(mine(TableRule)))
    rows = {row.table_ref: row for row in upkeep_copies.of_bank(db, bank_id)}
    if not tables:
        return 0
    cold_rules = cold.rules(db, bank_id)
    copies = {ref + upkeep_copies.HISTORY: ref for ref in rows if ref in tables}  # looked after like the table they belong to
    tables.update((copy, tables[ref]) for copy, ref in copies.items() if copy not in tables)
    now = datetime.now(timezone.utc)
    stats = {(s.destination_id, s.table_ref): s for s in db.query(LakeTableStat).filter(mine(LakeTableStat))}
    upkeep_jobs = db.query(PlatformJob).filter(mine(PlatformJob), PlatformJob.module == "upkeep")
    last: Dict[tuple, Dict[str, datetime]] = {}
    for destination_id, ref, kind, at in (
            upkeep_jobs.filter(PlatformJob.finished_at.isnot(None))
            .with_entities(PlatformJob.destination_id, PlatformJob.table_ref, PlatformJob.kind,
                           func.max(PlatformJob.finished_at))
            .group_by(PlatformJob.destination_id, PlatformJob.table_ref, PlatformJob.kind)):
        last.setdefault((destination_id, ref), {})[kind] = at
    compacted = {(j.destination_id, j.table_ref): j.result or {} for j in (
        upkeep_jobs.filter(PlatformJob.kind == "compact", PlatformJob.status == "succeeded")
        .distinct(PlatformJob.destination_id, PlatformJob.table_ref)
        .order_by(PlatformJob.destination_id, PlatformJob.table_ref, PlatformJob.finished_at.desc()))}
    still_open = {k for (k,) in upkeep_jobs.filter(PlatformJob.status.in_(("queued", "running")))
                  .with_entities(PlatformJob.dedupe_key)}
    lakes: Dict[UUID, Optional[Dict[str, Any]]] = {}

    queued = 0
    for ref, rule in tables.items():
        settings = settings_of(rule) if "upkeep" in modules else None
        if settings is not None and not settings.enabled:
            settings = None
        guarded = guard if rule is None else 0  # upkeep that a person switched off for a table stays off
        old_rows = "upkeep" in modules and rule is not None and rule.retention_days is not None
        if settings is None and not guarded and not old_rows and "cost" not in modules:
            continue
        place = destinations.place_of(rule, known, db) if rule else known[copies.get(ref, ref)]
        if ref in copies:
            place = {**place, "lock_as": copies[ref]}
        destination_id = place["destination_id"]
        if destination_id is None:
            continue
        if destination_id not in lakes:
            try:
                lakes[destination_id] = lake_of(destinations.find_destination(db, destination_id), bank_id)
            except destinations.Unsupported as exc:
                log.warning("no upkeep for destination %s: %s", destination_id, exc)
                lakes[destination_id] = None
        lake = lakes[destination_id]
        if lake is None:
            continue
        spot = (destination_id, ref)
        seen = last.get(spot, {})
        due = []
        if settings is not None or guarded or "cost" in modules:
            due = _due(settings, stats.get(spot), seen, compacted.get(spot, {}), now, catalog=lake["catalog"], guard=guarded)
        used = settings or (UpkeepSettings(keep_days=GUARD_DAYS, max_snapshots=guarded) if guarded else UpkeepSettings())
        for kind in due:
            if catalogs.refusal(lake["catalog"], kind) or _key(kind, destination_id, ref) in still_open:
                continue
            if kind == "expire" and ref in rows and history.beginning_needed(rows[ref]):
                continue
            more = None
            if kind == "compact":
                more = {"look_at_classes": cold.look_at_classes(facts.find(db, bank_id, destination_id, ref), spot in cold_rules)}
            queued += bool(enqueue(db, kind=kind, bank_id=bank_id, table_ref=ref, place=place, settings=used, more=more))
        if old_rows and _key(retention.RUN, destination_id, ref) not in still_open:
            queued += _queue_retention(db, bank_id, rule, ref, place, used, seen.get(retention.RUN), now)
    return queued


def _queue_cold(db: Session, bank_id: Optional[UUID]) -> int:
    rules = cold.rules(db, bank_id)
    if not rules:
        return 0
    known, now, queued = destinations.lake_tables(db, bank_id), datetime.now(timezone.utc), 0
    last = cold.last_runs(db, bank_id)
    settings = {r.table_ref: settings_of(r) for r in retention.owned(db.query(TableRule), TableRule, bank_id)}
    histories = {row.table_ref + upkeep_copies.HISTORY for row in upkeep_copies.of_bank(db, bank_id)}
    for (destination_id, ref), row in rules.items():
        table = ref.removesuffix(upkeep_copies.HISTORY) if ref in histories else ref
        place = known.get(table)
        if place is None or place["destination_id"] != destination_id:
            continue  # nobody copies the table there any more
        run = last.get((destination_id, ref))
        cold.tell_run(db, place["connection_id"], ref, run)
        if cold.due(run, now):
            queued += bool(enqueue(db, kind=cold.RUN, bank_id=bank_id, table_ref=ref, place={**place, "lock_as": table if table != ref else None},
                                   settings=settings.get(table) or UpkeepSettings(), more=cold.payload(row)))
    return queued


def _queue_retention(db: Session, bank_id: Optional[UUID], rule: TableRule, ref: str, place: Dict[str, Any], settings: UpkeepSettings,
                     last: Optional[datetime], now: datetime) -> bool:
    if last is not None and now - last < retention.EVERY:
        return False
    row = retention.find(db, bank_id, rule.table_ref)
    if not retention.approved(row, rule.retention_days, place["destination_id"]) or retention.holds(db, bank_id, rule.table_ref):
        return False
    return bool(enqueue(db, kind=retention.RUN, bank_id=bank_id, table_ref=ref, place=place, settings=settings,
                        more=retention.payload(row, rule.retention_days)))
