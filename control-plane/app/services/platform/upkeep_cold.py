"""Old files of a table move to a cheaper storage class, once a person has seen how many and said yes.

``lakeops`` counts the classes of all files once a day (job ``waste``) and moves files (job ``cold``, once a day). File names
stay the same, so no table changes. The prices are the customer's: without them there is no amount of money anywhere.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.connection import Connection
from app.models.platform import ModuleSetting, PlatformJob
from app.services.platform.upkeep_facts import GB
from app.services.platform.upkeep_history import _alert
from app.services.platform.upkeep_models import LakeColdStorage, LakeTableFacts
from app.services.platform.upkeep_retention import owned

RUN, PREVIEW = "cold", "cold_preview"
EVERY = timedelta(days=1)
AGAIN = timedelta(hours=1)  # after a run that failed
PREVIEW_COUNTS_FOR = timedelta(days=7)
CLASSES_KNOWN_FOR = timedelta(days=2)
PROPOSE_DAYS, PROPOSE_FROM = "90", GB
FAILED, OFFLINE = "lake_cold_failed", "lake_files_offline"

# As in internal/lake/classes.go: cheaper classes in which queries can still read, and the days that are charged at least.
CHOICES: Dict[str, Dict[str, int]] = {
    "s3": {"STANDARD_IA": 30, "ONEZONE_IA": 30, "GLACIER_IR": 90},
    "gcs": {"NEARLINE": 30, "COLDLINE": 90, "ARCHIVE": 365},
    "azure": {"Cool": 30, "Cold": 90},
}
# Files have to be brought back, for hours, before anybody can read them.
AWAY = {"s3": ("GLACIER", "DEEP_ARCHIVE"), "gcs": (), "azure": ("Archive",)}


def _now() -> datetime:
    return datetime.now(timezone.utc)


def is_cold(provider: Optional[str], name: str) -> bool:
    return name in CHOICES.get(provider or "", {}) or name in AWAY.get(provider or "", ())


def find(db: Session, bank_id: Optional[UUID], destination_id: Optional[UUID], table_ref: str) -> Optional[LakeColdStorage]:
    return owned(db.query(LakeColdStorage), LakeColdStorage, bank_id).filter(
        LakeColdStorage.destination_id == destination_id, LakeColdStorage.table_ref == table_ref).first()


def payload(row: LakeColdStorage) -> Dict[str, Any]:
    return {"days": row.after_days, "class": row.storage_class}


def approved(row: Optional[LakeColdStorage]) -> bool:
    return bool(row and row.approved_at and row.after_days and row.storage_class
                and row.approved_days == row.after_days and row.approved_class == row.storage_class)


def preview_fits(row: Optional[LakeColdStorage]) -> bool:
    seen = (row.preview if row else None) or {}
    return bool(row and row.preview_at and row.after_days and _now() - row.preview_at < PREVIEW_COUNTS_FOR
                and seen.get("days") == row.after_days and seen.get("class") == row.storage_class)


def save_preview(db: Session, job: PlatformJob, preview: Dict[str, Any]) -> None:
    row = find(db, job.bank_id, job.destination_id, job.table_ref)
    if row is not None:
        row.preview, row.preview_at = {**preview, "job_id": str(job.job_id)}, _now()


def allowed(db: Session, job_id: UUID) -> Tuple[bool, str]:
    """For a running job. Anything unclear is a no."""
    job = db.query(PlatformJob).filter(PlatformJob.job_id == job_id).first()
    if job is None or job.kind != RUN or job.status != "running":
        return False, "this job is not running"
    module = owned(db.query(ModuleSetting), ModuleSetting, job.bank_id).filter(ModuleSetting.module == "upkeep").first()
    if module is None or not module.enabled:
        return False, "the upkeep module was switched off"
    row = find(db, job.bank_id, job.destination_id, job.table_ref)
    asked = job.payload or {}
    if not approved(row) or asked.get("days") != row.after_days or asked.get("class") != row.storage_class:
        return False, "the rule for old files was changed or switched off"
    return True, ""


def rules(db: Session, bank_id: Optional[UUID]) -> Dict[tuple, LakeColdStorage]:
    return {(r.destination_id, r.table_ref): r for r in owned(db.query(LakeColdStorage), LakeColdStorage, bank_id) if approved(r)}


def due(last: Optional[PlatformJob], now: datetime) -> bool:
    if last is None:
        return True
    if last.finished_at is None:
        return False
    if last.status == "succeeded" and (last.result or {}).get("more"):
        return True
    return now - last.finished_at >= (EVERY if last.status == "succeeded" else AGAIN)


def last_runs(db: Session, bank_id: Optional[UUID]) -> Dict[tuple, PlatformJob]:
    jobs = (owned(db.query(PlatformJob), PlatformJob, bank_id).filter(PlatformJob.module == "upkeep", PlatformJob.kind == RUN)
            .distinct(PlatformJob.destination_id, PlatformJob.table_ref)
            .order_by(PlatformJob.destination_id, PlatformJob.table_ref, PlatformJob.created_at.desc()))
    return {(j.destination_id, j.table_ref): j for j in jobs}


def look_at_classes(facts: Optional[LakeTableFacts], moving: bool) -> bool:
    """Whether merging has to list the classes of the files first. Not when they were all seen in normal ones lately."""
    if moving or facts is None or facts.storage_at is None or _now() - facts.storage_at > CLASSES_KNOWN_FOR:
        return True
    seen = facts.storage or {}
    return any(is_cold(seen.get("provider"), name) for name in seen.get("current") or {})


def tell_run(db: Session, connection_id: Optional[UUID], table_ref: str, last: Optional[PlatformJob]) -> None:
    conn = _connection(db, connection_id)
    if conn is not None:
        failed = last is not None and last.status == "failed"
        _alert(db, conn, FAILED, f"Old files of {table_ref} do not move to the cheaper storage class",
               f"The last job failed: {last.error or 'no reason was given'}. The table itself is not affected." if failed else None)


def tell_offline(db: Session, connection_id: Optional[UUID], table_ref: str, storage: Optional[Dict[str, Any]]) -> None:
    conn, away = _connection(db, connection_id), int((storage or {}).get("offline_files") or 0)
    if conn is not None:
        _alert(db, conn, OFFLINE, f"{table_ref} has files that cannot be read",
               f"{away:,} files of the table are in an archive class. Queries that need them fail until they are brought back. "
               "Upkeep never puts files there: look for a lifecycle rule on the bucket." if away else None, "critical")


def _connection(db: Session, connection_id: Optional[UUID]) -> Optional[Connection]:
    return db.query(Connection).filter(Connection.connection_id == connection_id).first() if connection_id else None


# ── What it costs ───────────────────────────────────────────────────────────
def _month(size: int, price: Optional[float]) -> Optional[float]:
    return None if price is None else round(size / GB * price, 6)


def estimate(files: int, size: int, name: str, options: Dict[str, Any]) -> Dict[str, Any]:
    """What moving these files saves and costs, as far as the customer's prices tell."""
    normal, given = options["price_per_gb_month"], options["classes"].get(name, {})
    store, read, move = given.get("store"), given.get("read"), given.get("move")
    saves = None if normal is None or store is None else round(size / GB * (normal - store), 6)
    return {"saves_month": saves, "move_cost": None if move is None else round(files / 1000 * move, 6),
            "read_all_cost": None if read is None else round(size / GB * read, 6),
            # Above this share of the files read in a month, the cheaper class is the dearer one.
            "worth_below": None if not read or normal is None or store is None else round(max(0.0, (normal - store) / read), 4)}


def by_class(facts: Optional[LakeTableFacts], options: Dict[str, Any]) -> List[Dict[str, Any]]:
    seen = (facts.storage if facts else None) or {}
    provider, current, rest = seen.get("provider"), seen.get("current") or {}, seen.get("rest") or {}
    out = []
    for name in sorted({*current, *rest}, key=lambda n: (is_cold(provider, n), n)):
        now, other = current.get(name) or {}, rest.get(name) or {}
        cold = is_cold(provider, name)
        price = options["classes"].get(name, {}).get("store") if cold else options["price_per_gb_month"]
        size = int(now.get("bytes") or 0) + int(other.get("bytes") or 0)
        out.append({"name": name, "cold": cold, "offline": name in AWAY.get(provider or "", ()),
                    "files": int(now.get("files") or 0) + int(other.get("files") or 0), "bytes": size,
                    "current_bytes": int(now.get("bytes") or 0), "cost_month": _month(size, price),
                    "read_all_cost": estimate(0, int(now.get("bytes") or 0), name, options)["read_all_cost"] if cold else None})
    return out


def proposal(facts: Optional[LakeTableFacts], row: Optional[LakeColdStorage]) -> Optional[Dict[str, Any]]:
    """None while the table has a rule, or when too little is old."""
    seen = (facts.storage if facts else None) or {}
    old = (seen.get("old") or {}).get(PROPOSE_DAYS) or {}
    if seen.get("provider") not in CHOICES or (row is not None and row.after_days) or int(old.get("bytes") or 0) < PROPOSE_FROM:
        return None
    return {"days": int(PROPOSE_DAYS), "storage_class": next(iter(CHOICES[seen["provider"]])), "files": int(old["files"]),
            "bytes": int(old["bytes"]), "by_column": seen.get("by_column") or None}
