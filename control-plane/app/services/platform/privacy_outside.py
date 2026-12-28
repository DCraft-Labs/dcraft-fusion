"""Erasing a person in systems that are not ours: source databases, Kafka topics, Redis, Feast and others by webhook.

A place (``PrivacyPlace``) says how it is reached: its ``way``. Every erasure gets one task per place, which is a row of
``privacy_confirmations``. ``ask`` is the oldest way: somebody is asked and answers. The others move by themselves:

  database   look -> to_approve (a second person sees the rows) -> erase -> check -> done
  task       open (a signed task for the owner) -> check, if we can read the source -> done
  kafka      look -> erase -> waiting (until Kafka removed the messages) -> done
  redis, feast   look -> erase -> check -> done
  webhook    send -> waiting (until the system answers with a proof) -> done

``held``: a legal hold forbids it for now. ``stuck``: it cannot be done, and ``error`` says why. A task that is not done has no
``confirmed_at``. The work itself is in ``platform-go/internal/outside``; webhooks are in ``privacy_webhook``.
"""
from __future__ import annotations

import logging
from datetime import datetime, timedelta
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest, PlatformJob
from app.services.platform import jobs, privacy, privacy_sign
from app.services.platform.privacy_alerts import tell
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace, RequestFacts

log = logging.getLogger(__name__)

WAYS = {"ask": "Ask the person responsible", "database": "Delete the rows in the source database", "task": "Signed task for the owner of the source",
        "kafka": "Kafka topics", "redis": "Redis", "feast": "Feast with its online store in Redis", "webhook": "Webhook to another system",
        "hubspot": "Erase in HubSpot", "stripe": "Erase in Stripe", "salesforce": "Erase in Salesforce", "atlassian": "Delete the Atlassian account"}
CHECK, LOOK, ERASE = "place_check", "place_look", "place_erase"
JOBS = (LOOK, ERASE)
FILLED_AGAIN = ("kafka", "redis", "feast")  # from the source, so they are looked at once more after it
ROUNDS = 3  # erase again when the check still finds the person
KEEP = timedelta(days=60)  # after the deadline; then the person's value is wiped even if a place is still open
TOMBSTONES = timedelta(days=30)  # Kafka gives no date for them; after this time somebody is told
MOST = 100  # tasks in one round
SYSTEM = "service:privacy"


def _record(db: Session, req: ErasureRequest, action: str, row: PrivacyConfirmation, actor: str = SYSTEM, **facts: Any) -> None:
    from app.services.platform.privacy_erasure import record  # it needs this file
    record(db, req, actor, action, place=row.name, way=row.way, **facts)


def _alert(db: Session, req: ErasureRequest, row: PrivacyConfirmation, title: str, message: str, kind: str, severity: str = "high") -> None:
    tell(db, bank_id=row.bank_id, sub_tenant_id=req.sub_tenant_id, kind=kind, title=title, message=message, severity=severity,
         context={"erasure_request_id": str(row.erasure_request_id), "privacy_confirmation_id": str(row.privacy_confirmation_id)})


# ── The start and the end ───────────────────────────────────────────────────
def begin(db: Session, req: ErasureRequest, facts: Optional[RequestFacts], row: PrivacyConfirmation, place: PrivacyPlace) -> None:
    """A new task for a place that is more than a question. Joins the caller's transaction."""
    days = place.setup.get("deadline_days")
    due = req.deadline if not days else min(req.deadline, privacy.now() + timedelta(days=int(days)))
    row.state = {"task": "open", "webhook": "send"}.get(place.way, "look")
    row.due_at, row.next_at = due, privacy.now()
    if facts is not None:
        facts.person_for_places = req.person_encrypted
    if place.way == "task":
        row.facts = {"task": privacy_sign.signed(db, task_document(db, req, facts, row, place))}
        _alert(db, req, row, "A person has to be erased at the source", f"{row.name}: a signed task is waiting for the person responsible. It is due on {due:%d %B %Y}.",
               "erasure_task")
    db.flush()


def task_document(db: Session, req: ErasureRequest, facts: Optional[RequestFacts], row: PrivacyConfirmation, place: PrivacyPlace) -> Dict[str, Any]:
    from app.services.platform.privacy_places import names
    asked = names(db, [req.requested_by]).get(req.requested_by)
    return {
        "task": "Erase one person in this system", "task_id": str(row.privacy_confirmation_id), "erasure_request_id": str(req.erasure_request_id),
        "reference": facts.external_ref if facts else None, "place": place.name, "what_to_do": place.how, "due": row.due_at,
        "tables": [{"table": ".".join(x for x in (i.get("schema"), i["name"]) if x), "find_the_person_by": i.get("column")} for i in place.setup.get("items", [])],
        "who": f"This document does not name the person. {asked or 'Whoever made the request'} knows who it is, and the page of this task tells you whether "
               "a value is the right one before you delete anything.",
        "afterwards": "Say on the page of this task what was done." + (" This product then looks into the tables itself." if place.setup.get("source_id") else ""),
        "issued_at": privacy.now()}


def cancel(db: Session, req: ErasureRequest) -> None:
    """The request was rejected."""
    db.query(PrivacyConfirmation).filter(PrivacyConfirmation.erasure_request_id == req.erasure_request_id, PrivacyConfirmation.confirmed_at.is_(None),
                                         PrivacyConfirmation.way != "ask").update({"state": "cancelled", "next_at": None}, synchronize_session=False)
    facts = db.get(RequestFacts, req.erasure_request_id)
    if facts is not None:
        facts.person_for_places = None


def _tasks(db: Session, request_id: UUID) -> List[PrivacyConfirmation]:
    return db.query(PrivacyConfirmation).filter(PrivacyConfirmation.erasure_request_id == request_id, PrivacyConfirmation.way != "ask").all()


def done(db: Session, req: ErasureRequest, row: PrivacyConfirmation, outcome: str, **more: Any) -> None:
    at = privacy.now()
    row.state, row.outcome, row.confirmed_at, row.next_at, row.error = "done", outcome, at, None, None
    row.facts = {**row.facts, **more}
    _record(db, req, "place_done", row, outcome=outcome, rows=sum(p["rows"] for p in row.facts.get("erased", [])))
    others = [t for t in _tasks(db, req.erasure_request_id) if t.privacy_confirmation_id != row.privacy_confirmation_id]
    if row.way in ("database", "task") and outcome == "removed":
        for t in others:
            if t.way in FILLED_AGAIN and t.state == "done":
                t.state, t.confirmed_at, t.next_at, t.facts = "look", None, at, {**t.facts, "again": True}
    wipe(db, req.erasure_request_id)


def wipe(db: Session, request_id: UUID) -> None:
    db.flush()
    tasks = _tasks(db, request_id)
    for t in tasks:
        if t.confirmed_at:  # the record ids of an application are needed until the task is done, not longer
            t.facts = {k: v for k, v in t.facts.items() if k not in ("kept", "approved_ids")}
    if all(t.confirmed_at or t.state == "cancelled" for t in tasks):
        facts = db.get(RequestFacts, request_id)
        if facts is not None:
            facts.person_for_places = None


# ── One step ────────────────────────────────────────────────────────────────
def held(db: Session, req: ErasureRequest) -> bool:
    """Any hold on the person or on one of the tables stops everything outside, also one that the approver worked around for
    our own copies: we cannot tell which rows of a foreign system it is about."""
    from app.services.platform.privacy_erasure import covered_tables, left_out
    refs = {t.table_ref for t in covered_tables(db, req.bank_id)} | {t["table_ref"] for t in (req.plan or {}).get("tables", {}).values()}
    return bool(left_out(db, req) or privacy.active_holds(db, req.bank_id, req.person_hash, refs))


def _queue(db: Session, row: PrivacyConfirmation, kind: str, state: str) -> None:
    key = f"{kind}:{row.privacy_confirmation_id}"
    job = jobs.enqueue(db, module="privacy", kind=kind, bank_id=row.bank_id, exclusive=False, dedupe_key=key,
                       payload={"privacy_confirmation_id": str(row.privacy_confirmation_id)})
    if job is None:  # the one from before "look again" was pressed
        job = db.query(PlatformJob).filter(PlatformJob.dedupe_key == key, PlatformJob.status.in_(("queued", "running"))).first()
    row.state, row.facts = state, {**row.facts, "job_id": str(job.job_id)}


def _stuck(db: Session, req: ErasureRequest, row: PrivacyConfirmation, why: str, back: Optional[str]) -> None:
    """``back``: where it goes on by itself a day later."""
    if row.error != why:
        _record(db, req, "place_stuck", row, why=why)
        _alert(db, req, row, "A person could not be erased in another system", f"{row.name}: {why}", "erasure_place_stuck")
    row.state, row.error = "stuck", why[:2000]
    row.next_at = privacy.now() + timedelta(days=1) if back else None
    row.facts = {**row.facts, "back": back}


def _to_approve(db: Session, req: ErasureRequest, row: PrivacyConfirmation, report: Dict[str, Any], why: Optional[str] = None) -> None:
    row.state, row.next_at, row.approved_by, row.approved_at, row.error = "to_approve", None, None, None, why
    row.facts = {**row.facts, "parts": report["parts"], "notes": report.get("notes") or [], "looked_at": privacy.now().isoformat()}
    rows = sum(p["rows"] for p in report["parts"] if p["effect"] in ("delete", "cascade"))
    _alert(db, req, row, "Rows in a source database wait for approval", f"{row.name}: {rows} row(s) of a person would be deleted. Someone other than the "
           "person who asked for the erasure has to look at them and approve.", "erasure_place_approval")


def _until(parts: List[Dict[str, Any]]) -> Optional[datetime]:
    days = [datetime.fromisoformat(p["until"].replace("Z", "+00:00")) for p in parts if p.get("until") and p["rows"]]
    return max(days) if days else None


def _wait_for_kafka(db: Session, req: ErasureRequest, row: PrivacyConfirmation, report: Dict[str, Any], first: bool) -> None:
    parts, at = report["parts"], privacy.now()
    before = {p["name"]: p.get("until") for p in row.facts.get("parts", [])}
    if not first:  # the date does not move while nobody writes about the person any more
        parts = [{**p, "until": before.get(p["name"]) or p.get("until")} for p in parts]
    row.facts = {**row.facts, "parts": parts, **({"notes": report.get("notes") or [], "erased_at": at.isoformat()} if first else {})}
    hard = [p["stuck"] for p in parts if p.get("stuck")]
    if hard:
        _stuck(db, req, row, " ".join(hard), "look")
        return
    if not report["left"]:
        done(db, req, row, "removed", checked=True)
        return
    until = _until(parts)
    late = (until or datetime.fromisoformat(row.facts["erased_at"]) + TOMBSTONES) + timedelta(days=1)
    if at > late and not row.facts.get("told_late"):
        _alert(db, req, row, "Kafka still has messages of an erased person", f"{row.name}: the messages should be gone by now. Check that the clean-up of the topic runs.",
               "erasure_place_late")
        row.facts = {**row.facts, "told_late": True}
    row.state, row.error, row.next_at = "waiting", None, max(at + timedelta(hours=1), min(until or at + timedelta(days=1), at + timedelta(days=1)))


def _collect(db: Session, req: ErasureRequest, row: PrivacyConfirmation) -> None:
    job = db.get(PlatformJob, UUID(row.facts["job_id"]))
    if job is not None and job.status in ("queued", "running"):
        return
    before = {"looking": "look", "erasing": "erase", "checking": "check"}[row.state]
    if job is None or job.status == "failed":
        _stuck(db, req, row, (job.error if job else None) or "The work was lost", before)
        return
    report = job.result
    from app.services.platform import privacy_apps  # it needs this file
    if row.way in privacy_apps.APPS:
        privacy_apps.collect(db, req, row, report, before)
        job.result = {k: v for k, v in report.items() if k != "keep"}  # the task has them, for as long as it needs them
        return
    if row.way == "kafka":
        if before == "look" and report["left"] and not any(p.get("stuck") for p in report["parts"]):
            row.state = "erase"
        elif before == "look" and not report["left"] and not any(p.get("stuck") for p in report["parts"]):
            done(db, req, row, "removed" if row.facts.get("erased") else "not_there", checked=True, parts=report["parts"])
        else:
            if before == "erase":
                row.facts = {**row.facts, "erased": report["parts"]}
                _record(db, req, "place_erased", row, parts=[{k: p[k] for k in ("name", "rows", "effect")} for p in report["parts"]])
            _wait_for_kafka(db, req, row, report, before == "erase" or not row.facts.get("erased_at"))
        return
    if before == "erase":
        if report.get("blocked"):
            _to_approve(db, req, row, report, report["blocked"])
            return
        row.facts = {**row.facts, "erased": report["parts"], "notes": report.get("notes") or [], "erased_at": privacy.now().isoformat(), "rounds": row.facts.get("rounds", 0) + 1}
        row.state = "check"
        _record(db, req, "place_erased", row, parts=[{k: p[k] for k in ("name", "rows", "effect")} for p in report["parts"]])
        return
    rows = [p for p in report["parts"] if p["rows"]]
    if not rows:
        done(db, req, row, "removed" if row.facts.get("erased") or row.way == "task" and row.outcome == "removed" else "not_there", checked=True)
    elif row.way == "task":
        row.state, row.next_at, row.error = "open", None, "After it was said to be done, the person was still there: " + ", ".join(f"{p['rows']} row(s) in {p['name']}" for p in rows)
        row.outcome, row.confirmed_by = None, None
        _record(db, req, "place_still_there", row, parts=[{"name": p["name"], "rows": p["rows"]} for p in rows])
        _alert(db, req, row, "A person is still in a source", f"{row.name}: {row.error}", "erasure_place_stuck")
    elif row.way == "database":
        if report.get("blocked"):
            row.facts = {**row.facts, "parts": report["parts"], "notes": report.get("notes") or []}
            _stuck(db, req, row, report["blocked"], None)
        else:
            _to_approve(db, req, row, report, "The person came back after the rows were deleted" if row.facts.get("erased") else None)
    elif row.facts.get("rounds", 0) >= ROUNDS:
        row.facts = {**row.facts, "rounds": 0}
        _stuck(db, req, row, "The person was erased three times and was there again each time. Something still writes them", "erase")
    else:
        row.state = "erase"


def step(db: Session, req: ErasureRequest, row: PrivacyConfirmation) -> None:
    """One step, in the caller's transaction. ``row`` must be locked."""
    at = privacy.now()
    if row.way == "task" and row.state == "open" or row.state in ("to_approve", "cancelled", "done"):
        return
    if row.state in ("looking", "erasing", "checking"):
        _collect(db, req, row)
        return
    if row.next_at and row.next_at > at:
        return
    if row.state == "stuck" and row.facts.get("back"):
        row.state = row.facts["back"]
    if row.state in ("look", "erase", "send", "held") and held(db, req):
        if row.state != "held":
            row.facts = {**row.facts, "back": row.state}
            _record(db, req, "place_held", row)
        row.state, row.error, row.next_at = "held", "A legal hold covers this person or one of the tables, so nothing is done here", at + timedelta(hours=1)
        return
    if row.state == "held":
        row.state, row.error = row.facts.get("back") or "look", None
    if row.way == "webhook":
        from app.services.platform import privacy_webhook
        privacy_webhook.step(db, req, row)
    elif row.state == "look":
        _queue(db, row, LOOK, "looking")
    elif row.state == "erase":
        _queue(db, row, ERASE, "erasing")
    elif row.state in ("check", "waiting"):
        _queue(db, row, LOOK, "checking")


# ── The round ───────────────────────────────────────────────────────────────
def _follow_checks(db: Session) -> None:
    """Whether the logins of new and changed places work."""
    for place in db.query(PrivacyPlace).filter(PrivacyPlace.state == "checking", PrivacyPlace.retired_at.is_(None)).with_for_update(skip_locked=True):
        job = db.get(PlatformJob, UUID(place.setup["job_id"])) if place.setup.get("job_id") else None
        if job is not None and job.status in ("queued", "running") and not job.error:
            continue
        ok = job is not None and job.status == "succeeded"
        place.state, place.checked_at = "working" if ok else "failed", privacy.now()
        place.reason = None if ok else (job.error if job else "The check was lost")
        if ok:
            place.setup = {**place.setup, "notes": (job.result or {}).get("notes") or []}


def advance_all(db: Session) -> int:
    """Moves every open task one step on. Each in its own transaction."""
    _follow_checks(db)
    db.commit()
    at = privacy.now()
    ids = [i for (i,) in db.query(PrivacyConfirmation.privacy_confirmation_id).filter(
        PrivacyConfirmation.way != "ask", PrivacyConfirmation.confirmed_at.is_(None), PrivacyConfirmation.state.notin_(("to_approve", "cancelled", "open")),
        (PrivacyConfirmation.next_at.is_(None)) | (PrivacyConfirmation.next_at <= at) | PrivacyConfirmation.state.in_(("looking", "erasing", "checking")),
        ~((PrivacyConfirmation.state == "stuck") & PrivacyConfirmation.next_at.is_(None))).order_by(PrivacyConfirmation.next_at.nullsfirst()).limit(MOST)]
    db.commit()
    for one in ids:
        try:
            row = db.query(PrivacyConfirmation).filter(PrivacyConfirmation.privacy_confirmation_id == one).populate_existing().with_for_update(skip_locked=True).first()
            if row is not None and row.confirmed_at is None:
                step(db, db.get(ErasureRequest, row.erasure_request_id), row)
            db.commit()
        except Exception as exc:  # its text could hold personal data
            db.rollback()
            log.error("place of an erasure %s could not advance: %s", one, type(exc).__name__)
    _late(db, at)
    return len(ids)


def _late(db: Session, at: datetime) -> None:
    """Tells once when a task has passed its own day, and gives up long after the deadline."""
    for row in db.query(PrivacyConfirmation).filter(PrivacyConfirmation.way != "ask", PrivacyConfirmation.confirmed_at.is_(None), PrivacyConfirmation.due_at < at,
                                                    PrivacyConfirmation.state != "cancelled", ~PrivacyConfirmation.facts.has_key("told_due")).limit(MOST).with_for_update(skip_locked=True):
        req = db.get(ErasureRequest, row.erasure_request_id)
        _alert(db, req, row, "An erasure in another system is late", f"{row.name}: it was due on {row.due_at:%d %B %Y} and is not done. {row.error or ''}".strip(), "erasure_place_late", "critical")
        row.facts = {**row.facts, "told_due": True}
    for facts, req in (db.query(RequestFacts, ErasureRequest).join(ErasureRequest, ErasureRequest.erasure_request_id == RequestFacts.erasure_request_id)
                       .filter(RequestFacts.person_for_places.isnot(None), ErasureRequest.closed_at.isnot(None), ErasureRequest.deadline < at - KEEP).limit(MOST)):
        facts.person_for_places = None
        for row in _tasks(db, req.erasure_request_id):
            if row.confirmed_at is None:
                row.state, row.next_at, row.error = "stuck", None, f"It was not done within {KEEP.days} days after the deadline, so the person's value was wiped here. Nothing more is tried"
                row.facts = {**row.facts, "back": None}
                _record(db, req, "place_given_up", row)
    db.commit()
