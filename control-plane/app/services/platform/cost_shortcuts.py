"""Queries that need not run on Trino: earlier results that are used again, and queries that DuckDB
can answer for less. policyd counts them, this adds them up and says which queries may move."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy import and_, case, func
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.cost_more import CostMove, CostSaving
from app.services.platform.cost_alerts import close_alert, raise_alert
from app.services.platform.cost_waste import NO_BANK_ID, owned

WATCHED = timedelta(days=7)  # from the first run with the same result on both engines
COMPARED = 5  # runs with the same result, and none with another one
FORGET = timedelta(days=90)
QUIET = timedelta(minutes=5)
COUNTS = ("runs", "could_move", "moved", "fell_back", "same", "different", "unclear", "reused", "saved_usd", "could_save_usd")
ALERT = "shortcuts"


def _may_move(m, now: datetime):
    return and_(m.different == 0, m.same >= COMPARED, m.first_same_at <= now - WATCHED, m.result_columns.isnot(None))


def store(db: Session, bank_id: Optional[UUID], rows: List[Dict[str, Any]], problem: Optional[str]) -> Dict[str, Any]:
    now, m, d = datetime.now(timezone.utc), CostMove, CostSaving
    # One order for all, so that two copies of policyd never wait for each other.
    rows = sorted({r["fingerprint"]: r for r in rows}.values(), key=lambda r: r["fingerprint"])
    for at in range(0, len(rows), 1000):
        put = insert(m).values([{**r, "bank_id": bank_id, "last_seen_at": now,
                                 "first_same_at": now if r["same"] else None} for r in rows[at:at + 1000]])
        new = put.excluded
        # Other columns than before mean that a table changed: then watching starts again.
        changed = and_(new.result_columns.isnot(None), m.result_columns.isnot(None), new.result_columns != m.result_columns)
        add = {c: getattr(m, c) + new[c] for c in COUNTS}
        add["same"] = case((changed, new.same), else_=add["same"])
        db.execute(put.on_conflict_do_update(index_elements=[func.coalesce(m.bank_id, NO_BANK_ID), m.fingerprint], set_={
            **add, "last_seen_at": now, "sql_shape": func.coalesce(func.nullif(m.sql_shape, ""), new.sql_shape),
            "first_same_at": case((changed, new.first_same_at), else_=func.coalesce(m.first_same_at, new.first_same_at)),
            "result_columns": func.coalesce(new.result_columns, m.result_columns),
            "reason": case((new.reason != "", new.reason), (new.could_move > 0, ""), else_=m.reason),
            "difference": func.coalesce(func.nullif(new.difference, ""), m.difference),
            "trino_ms": func.coalesce(func.nullif(new.trino_ms, 0), m.trino_ms),
            "duckdb_ms": func.coalesce(func.nullif(new.duckdb_ms, 0), m.duckdb_ms)}))
    totals = {c: sum(r[c] for r in rows) for c in ("runs", "reused", "moved", "saved_usd")}
    before = owned(db.query(d.problem), d, bank_id).order_by(d.day.desc()).limit(1).scalar() or ""
    put = insert(d).values(bank_id=bank_id, day=now.date(), problem=before if problem is None else problem, seen_at=now, **totals)
    db.execute(put.on_conflict_do_update(index_elements=[func.coalesce(d.bank_id, NO_BANK_ID), d.day], set_={
        **{c: getattr(d, c) + put.excluded[c] for c in totals}, "problem": put.excluded.problem, "seen_at": now}))
    if problem:
        raise_alert(db, bank_id, ALERT, kind="cost_shortcuts", severity="warning", title="Queries cannot be reused or moved",
                    message=f"{problem}. Queries that need it run on Trino until this is solved.")
    elif problem == "":
        close_alert(db, bank_id, ALERT, "It works again")
    for r in rows:
        if r["different"]:
            shape = owned(db.query(m.sql_shape), m, bank_id).filter(m.fingerprint == r["fingerprint"]).scalar()
            raise_alert(db, bank_id, f"move:{r['fingerprint']}", kind="cost_shortcuts", severity="warning",
                        title="A query gives another result on DuckDB",
                        message=f"It stays on Trino. {r['difference']}. The query: {shape[:1000]}")
    owned(db.query(m), m, bank_id).filter(m.last_seen_at < now - FORGET).delete(synchronize_session=False)
    db.commit()
    return {"approved": {f: c for f, c in owned(db.query(m.fingerprint, m.result_columns), m, bank_id).filter(_may_move(m, now))}}


def report(db: Session, bank_id: Optional[UUID], days: int, limit: int = 200) -> Dict[str, Any]:
    now, m, d = datetime.now(timezone.utc), CostMove, CostSaving
    since = now - timedelta(days=days)
    total = (owned(db.query(func.coalesce(func.sum(d.runs), 0), func.coalesce(func.sum(d.reused), 0), func.coalesce(func.sum(d.moved), 0),
                            func.coalesce(func.sum(d.saved_usd), 0.0)), d, bank_id).filter(d.day >= since.date()).one())
    last = owned(db.query(d.seen_at, d.problem), d, bank_id).order_by(d.day.desc()).first()
    found = (owned(db.query(m, _may_move(m, now).label("ready")), m, bank_id).filter(m.last_seen_at >= since)
             .order_by((m.saved_usd + m.could_save_usd).desc(), m.runs.desc()).limit(limit))
    fields = ("fingerprint", "sql_shape", "reason", "difference", "trino_ms", "duckdb_ms", "last_seen_at", *COUNTS)
    return {"seen_at": last.seen_at if last else None, "running": bool(last and now - last.seen_at < QUIET),
            "problem": last.problem if last else "",
            "runs": int(total[0]), "reused": int(total[1]), "moved": int(total[2]), "saved_usd": float(total[3]),
            "watch_days": WATCHED.days, "compare": COMPARED,
            "queries": [{**{f: getattr(r.CostMove, f) for f in fields}, "ready": bool(r.ready),
                         "days": min((now - r.CostMove.first_same_at).days, WATCHED.days) if r.CostMove.first_same_at else 0} for r in found]}


def watch_again(db: Session, bank_id: Optional[UUID], fingerprint: str) -> bool:
    """Forget what the comparisons gave, for example after an engine was updated."""
    m = CostMove
    done = owned(db.query(m), m, bank_id).filter(m.fingerprint == fingerprint).update(
        {"same": 0, "different": 0, "unclear": 0, "difference": "", "first_same_at": None, "result_columns": None}, synchronize_session=False)
    if done:
        close_alert(db, bank_id, f"move:{fingerprint}", "The query is watched again")
    return bool(done)
