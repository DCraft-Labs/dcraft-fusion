"""Places with personal data outside this product: backups, topics, caches, the source itself.

The customer lists them with a person who is responsible. Where nothing more is set up (``way`` is ``ask``), that person is
asked for every erasure, and the certificate says "confirmed by ... on ..." or "open", never that we erased anything
there. For the other ways see ``privacy_outside``.
"""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.models.auth import User
from app.models.platform import ErasureRequest
from app.services.platform.privacy import owned
from app.services.platform import privacy_outside
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace, RequestFacts

KINDS = {"backup": "Backup", "topic": "Kafka topic", "cache": "Cache", "source": "Source database", "feature_store": "Feature store",
         "export": "Export or file share", "other": "Other"}
OUTCOMES = {"removed": "The person was removed", "expires": "The data goes away by itself on a fixed day", "not_there": "The person was not there"}


def ask(db: Session, req: ErasureRequest) -> None:
    """One open question or task for each place, when an erasure starts. Joins the caller's transaction."""
    facts = db.get(RequestFacts, req.erasure_request_id)
    for place in owned(db.query(PrivacyPlace), PrivacyPlace, req.bank_id).filter(PrivacyPlace.retired_at.is_(None)):
        new = db.execute(insert(PrivacyConfirmation).values(
            bank_id=req.bank_id, erasure_request_id=req.erasure_request_id, privacy_place_id=place.privacy_place_id, name=place.name, way=place.way,
            kind=place.kind, responsible_id=place.responsible_id).on_conflict_do_nothing().returning(PrivacyConfirmation.privacy_confirmation_id)).scalar()
        if new and place.way != "ask":
            if facts is None:
                facts = RequestFacts(erasure_request_id=req.erasure_request_id, bank_id=req.bank_id, origin="console", excluded=[], tell_tries=0)
                db.add(facts)
            privacy_outside.begin(db, req, facts, db.get(PrivacyConfirmation, new), place)


def names(db: Session, ids: List[Optional[UUID]]) -> Dict[UUID, str]:
    wanted = {i for i in ids if i}
    return {u: name for u, name in db.query(User.user_id, User.username).filter(User.user_id.in_(wanted))} if wanted else {}


def of_request(db: Session, request_id: UUID) -> List[PrivacyConfirmation]:
    return (db.query(PrivacyConfirmation).filter(PrivacyConfirmation.erasure_request_id == request_id)
            .order_by(PrivacyConfirmation.name, PrivacyConfirmation.privacy_confirmation_id).all())


def for_certificate(db: Session, request_id: UUID) -> List[Dict[str, Any]]:
    rows = [r for r in of_request(db, request_id) if r.way == "ask"]
    called = names(db, [i for r in rows for i in (r.responsible_id, r.confirmed_by)])
    out = []
    for r in rows:
        who = called.get(r.confirmed_by) or str(r.confirmed_by)
        out.append({
            "place": r.name, "kind": KINDS.get(r.kind, r.kind), "responsible": called.get(r.responsible_id) or str(r.responsible_id),
            "state": f"confirmed by {who} on {r.confirmed_at:%d %B %Y}" if r.confirmed_at else "open",
            "what_was_said": OUTCOMES.get(r.outcome) if r.confirmed_at else None, "note": r.note,
        })
    return out


def every_place(db: Session, request_id: UUID, keys: Optional[Dict[str, Any]]) -> List[Dict[str, Any]]:
    """All places outside in the words erased, unreadable, waiting and not reachable, and how we know."""
    rows = of_request(db, request_id)
    called = names(db, [i for r in rows for i in (r.confirmed_by, r.approved_by)])
    out = []
    for r in rows:
        facts, who = r.facts or {}, called.get(r.confirmed_by)
        parts = facts.get("erased") or facts.get("parts") or []
        checked = bool(facts.get("checked"))
        if r.confirmed_at:
            state = {"removed": "erased", "not_there": "nothing was there", "expires": "waiting"}.get(r.outcome, r.outcome)
        elif r.state == "stuck":
            state = "not reachable"
        else:
            state = "not reachable" if r.state == "cancelled" else "waiting"
        until = max((p["until"] for p in facts.get("parts") or [] if p.get("until") and p["rows"]), default=None) if state == "waiting" else None
        out.append({
            "place": r.name, "kind": KINDS.get(r.kind, r.kind), "way": privacy_outside.WAYS.get(r.way, r.way), "state": state,
            "how_we_know": None if not r.confirmed_at else "This product looked again and found nothing" if checked else
                           f"Said by {who or r.confirmed_by}, not checked by this product" if r.confirmed_by else "Said by the system itself, not checked by this product",
            "what": [{k: p.get(k) for k in ("name", "rows", "how", "effect")} for p in parts], "notes": facts.get("notes") or [],
            "gone_by": until or (r.note if r.outcome == "expires" else None), "due": r.due_at, "done_at": r.confirmed_at,
            "approved_by": called.get(r.approved_by) or (str(r.approved_by) if r.approved_by else None), "proof": facts.get("proof"),
            "problem": r.error, "note": r.note})
    if keys and keys.get("destroyed"):
        out.append({"place": "Backups and copies of the encrypted columns", "kind": KINDS["backup"], "way": "One key per person", "state": "unreadable",
                    "how_we_know": "The person's key was destroyed. The exceptions stand under keys",
                    "what": [], "notes": [], "gone_by": None, "due": None, "done_at": None, "approved_by": None, "proof": None, "problem": None, "note": None})
    return out
