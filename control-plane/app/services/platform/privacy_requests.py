"""Creates erasure requests, whoever sends them, warns before their deadline, and answers the sender."""
from __future__ import annotations

import csv
import hashlib
import hmac
import io
import json
import logging
import secrets
from datetime import timedelta
from typing import Any, Dict, List, Optional
from uuid import UUID

import httpx
from cryptography.fernet import InvalidToken
from sqlalchemy import and_, func, or_, select
from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest, LegalHold, ModuleSetting
from app.services.platform import evidence, privacy, privacy_laws, privacy_spelling
from app.services.platform.privacy_alerts import tell
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyIntake, RequestFacts
from app.utils import public_http
from app.utils.crypto import decrypt_secret, encrypt_secret

log = logging.getLogger(__name__)

MOST_ROWS, MOST_BYTES = 5000, 5_000_000
COLUMNS = ("person", "reason", "law", "reference")
TRIES = 20
# What a system outside is told. Our own words for the steps can change, these must not.
OUTSIDE = {"requested": "received", "approved": "in_progress", "running": "in_progress", "verifying": "in_progress",
           "blocked_by_hold": "on_hold", "failed": "delayed", "completed": "completed", "rejected": "rejected"}


class Refused(Exception):
    """The request cannot be taken. The text names no person."""

    def __init__(self, text: str, already: bool = False):
        super().__init__(text)
        self.already = already


def raw_options(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    row = privacy.owned(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "privacy").first()
    return (row.options if row else None) or {}


def create(db: Session, *, bank_id: Optional[UUID], sub_tenant_id: Optional[UUID], person: str, reason: str, requested_by: UUID,
           actor: str, law: Optional[str] = None, origin: str = "console", intake: Optional[UUID] = None,
           reference: Optional[str] = None) -> ErasureRequest:
    """Joins the caller's transaction. ``person`` is encrypted at once and appears in no error."""
    if not privacy.normalize(person):
        raise Refused("The person is empty")
    if len(person) > 512:
        raise Refused("The person's value is longer than 512 characters")
    if privacy.mentions(reason, person) or privacy.mentions(reference, person):
        raise Refused("The reason and the reference are kept after the person is erased. Do not write the person's value in them")
    options = raw_options(db, bank_id)
    law = law or privacy_laws.default_law(options)
    if law not in privacy_laws.LAWS:
        raise Refused(f"Unknown law. Use one of: {', '.join(privacy_laws.LAWS)}")
    person_hash = _hash_of(db, bank_id, person)
    # Two requests for one person at the same moment: the second waits here and then finds the first.
    db.execute(_one_at_a_time(bank_id, person_hash))
    already = (privacy.owned(db.query(ErasureRequest.erasure_request_id), ErasureRequest, bank_id)
               .filter(ErasureRequest.person_hash == person_hash, ErasureRequest.closed_at.is_(None)).first())
    if already:
        raise Refused(f"This person already has an open request: {already[0]}", already=True)
    at = privacy.now()
    req = ErasureRequest(bank_id=bank_id, sub_tenant_id=sub_tenant_id, created_by=requested_by, person_encrypted=encrypt_secret(person),
                         person_hash=person_hash, status="requested", deadline=privacy_laws.deadline(options, law, at),
                         requested_by=requested_by, plan={"reason": reason})
    db.add(req)
    db.flush()
    db.add(RequestFacts(erasure_request_id=req.erasure_request_id, bank_id=bank_id, law=law, origin=origin, privacy_intake_id=intake,
                        external_ref=reference, excluded=[], tell_tries=0, told_status="received" if intake else None))
    evidence.append(db, bank_id=bank_id, actor=actor, kind="erasure", subject=str(req.erasure_request_id),
                    body={"action": "requested", "law": law, "deadline": req.deadline.isoformat(), "origin": origin})
    db.flush()
    return req


def _hash_of(db: Session, bank_id: Optional[UUID], person: str) -> str:
    """Before all spellings of a UUID and of accents had one hash, a legal hold or a request took the hash of the text as
    it was typed. Then that one is used again: otherwise the hold would not be found."""
    all_hashes = [privacy.hash_of(s) for s in privacy_spelling.of_text(person)]
    for model, still in ((LegalHold, LegalHold.released_at), (ErasureRequest, ErasureRequest.closed_at)):
        found = privacy.owned(db.query(model.person_hash), model, bank_id).filter(model.person_hash.in_(all_hashes), still.is_(None)).first()
        if found:
            return found[0]
    return all_hashes[0]


def _one_at_a_time(bank_id: Optional[UUID], person_hash: str):
    return select(func.pg_advisory_xact_lock(func.hashtextextended(f"erasure:{bank_id}:{person_hash}", 0)))


def facts_of(db: Session, ids: List[UUID]) -> Dict[UUID, RequestFacts]:
    return {f.erasure_request_id: f for f in db.query(RequestFacts).filter(RequestFacts.erasure_request_id.in_(ids))} if ids else {}


# ── Many people from a file ─────────────────────────────────────────────────
def read_file(raw: bytes) -> List[Dict[str, Any]]:
    """Rows as {line, person, reason, law, reference}. Errors name lines and columns, never values."""
    if len(raw) > MOST_BYTES:
        raise Refused(f"The file is larger than {MOST_BYTES // 1_000_000} MB")
    try:
        text = raw.decode("utf-8-sig")
    except UnicodeDecodeError:
        raise Refused("The file is not UTF-8 text. Save it as CSV UTF-8") from None
    first = text.split("\n", 1)[0]
    reader = csv.reader(io.StringIO(text), delimiter=max(",;\t", key=first.count), strict=True)
    try:
        head = [h.strip().lower() for h in next(reader, [])]
        if "person" not in head:
            raise Refused("The first line must name the columns, and one of them must be 'person'")
        if len(set(head)) != len(head):
            raise Refused("A column is named twice in the first line")
        rows = []
        for cells in reader:
            if not any(c.strip() for c in cells):
                continue
            if len(rows) >= MOST_ROWS:
                raise Refused(f"The file has more than {MOST_ROWS} people. Split it")
            row = {k: v for k, v in zip(head, cells) if k in COLUMNS}
            rows.append({"line": reader.line_num, "fits": len(cells) == len(head), **{k: (row.get(k) or "").strip() for k in COLUMNS[1:]},
                         "person": row.get("person") or ""})
    except csv.Error:
        raise Refused(f"Line {reader.line_num} is not valid CSV") from None
    if not rows:
        raise Refused("The file names no people")
    return rows


def take_file(db: Session, rows: List[Dict[str, Any]], *, reason: str, law: Optional[str], save: bool, **who: Any) -> Dict[str, Any]:
    """Creates a request for every line that can be taken, and says why for the others."""
    made, refused, seen = [], [], set()
    for row in rows:
        try:
            if not row["fits"]:
                raise Refused("This line has another number of cells than the first line")
            key = privacy.normalize(row["person"])
            if key in seen:
                raise Refused("The same person is in an earlier line", already=True)
            with db.begin_nested() as part:
                req = create(db, person=row["person"], reason=(row["reason"] or reason)[:2000], law=row["law"].lower() or law,
                             origin="file", reference=row["reference"][:255] or None, **who)
                seen.add(key)
                made.append({"line": row["line"], "erasure_request_id": str(req.erasure_request_id), "deadline": req.deadline})
                if not save:
                    part.rollback()
        except Refused as exc:
            refused.append({"line": row["line"], "reason": str(exc), "already": exc.already})
    return {"people": len(rows), "taken": len(made), "refused": refused, "requests": made if save else [], "saved": save}


# ── Systems outside ─────────────────────────────────────────────────────────
def token_hash(token: str) -> str:
    return hashlib.sha256(token.encode("utf-8", "replace")).hexdigest()


def new_token() -> str:
    return "pi_" + secrets.token_urlsafe(32)


def outside(req: ErasureRequest, facts: Optional[RequestFacts]) -> Dict[str, Any]:
    """What a system outside may see: no table names, no person."""
    return {"request_id": str(req.erasure_request_id), "reference": facts.external_ref if facts else None, "status": OUTSIDE[req.status],
            "received_at": req.created_at.isoformat(), "deadline": req.deadline.isoformat(),
            "closed_at": req.closed_at.isoformat() if req.closed_at else None}


def signature(secret: str, stamp: str, body: str) -> str:
    return hmac.new(secret.encode(), f"{stamp}.{body}".encode(), hashlib.sha256).hexdigest()


def answer_due(db: Session, most: int = 5) -> int:
    """Tells systems outside when the status of a request changed. Commits after each."""
    at, sent = privacy.now(), 0
    rows = (db.query(RequestFacts.erasure_request_id, RequestFacts.told_status, ErasureRequest.status)
            .join(ErasureRequest, ErasureRequest.erasure_request_id == RequestFacts.erasure_request_id)
            .join(PrivacyIntake, PrivacyIntake.privacy_intake_id == RequestFacts.privacy_intake_id)
            .filter(PrivacyIntake.callback_url.isnot(None), PrivacyIntake.revoked_at.is_(None), RequestFacts.tell_tries < TRIES,
                    (RequestFacts.tell_after.is_(None)) | (RequestFacts.tell_after <= at),
                    # everything that changed since; the closed ones once more until they were told
                    (ErasureRequest.closed_at.is_(None)) | (RequestFacts.told_status.notin_(("completed", "rejected"))))
            .order_by(RequestFacts.tell_after.nullsfirst()))
    due = [i for i, told, now_is in rows if told != OUTSIDE[now_is]][:most]
    db.commit()
    for request_id in due:
        facts = (db.query(RequestFacts).filter(RequestFacts.erasure_request_id == request_id).populate_existing()
                 .with_for_update(skip_locked=True).first())
        if facts is None or facts.tell_after and facts.tell_after > at:
            db.commit()
            continue
        req, intake = db.get(ErasureRequest, request_id), db.get(PrivacyIntake, facts.privacy_intake_id)
        body, error = outside(req, facts), None
        try:
            stamp = str(int(at.timestamp()))
            # The receiver writes the JSON again in this form (sorted, no spaces) before checking the signature.
            text = json.dumps(body, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
            secret = decrypt_secret(intake.callback_secret_encrypted) if intake.callback_secret_encrypted else ""
            code, _ = public_http.send_json(intake.callback_url, body, timeout=5.0, headers={
                "X-Timestamp": stamp, "X-Signature": f"sha256={signature(secret, stamp, text)}"})
            error = None if 200 <= code < 300 else f"It answered with status {code}"
        except public_http.BlockedAddress as exc:
            error = str(exc)
        except httpx.HTTPError as exc:
            error = f"It did not answer ({type(exc).__name__})"
        except InvalidToken:
            error = "The secret for the signature cannot be decrypted"
        if error is None:
            facts.told_status, facts.tell_after, facts.tell_tries, facts.tell_error = body["status"], None, 0, None
            sent += 1
        else:
            facts.tell_tries += 1
            facts.tell_error = error
            facts.tell_after = privacy.now() + min(timedelta(minutes=2 ** facts.tell_tries), timedelta(hours=12))
            if facts.tell_tries == TRIES:
                tell(db, bank_id=facts.bank_id, sub_tenant_id=req.sub_tenant_id, kind="erasure_answer_failed", title="An answer about an erasure was not delivered",
                     message=f"{intake.name} was not told that a request is {body['status']}: {error}. It is not tried again.",
                     context={"erasure_request_id": str(request_id)})
        db.commit()
    return sent


# ── Deadlines ───────────────────────────────────────────────────────────────
def warn_due(db: Session) -> int:
    """One warning some days before the deadline, and one when it has passed. Commits."""
    at, count, options = privacy.now(), 0, {}
    unanswered = dict(db.query(PrivacyConfirmation.erasure_request_id, func.count()).filter(
        PrivacyConfirmation.confirmed_at.is_(None)).group_by(PrivacyConfirmation.erasure_request_id).all())
    late = db.query(ErasureRequest).filter(ErasureRequest.deadline <= at + timedelta(days=90), or_(ErasureRequest.closed_at.is_(None), and_(
        ErasureRequest.status == "completed", ErasureRequest.erasure_request_id.in_(list(unanswered))))).all()
    facts = facts_of(db, [r.erasure_request_id for r in late])
    for req in late:
        if req.bank_id not in options:
            options[req.bank_id] = raw_options(db, req.bank_id)
        if req.deadline > at + timedelta(days=privacy_laws.warn_days(options[req.bank_id])):
            continue
        row = facts.get(req.erasure_request_id)
        if row is None:  # made before laws were kept
            row = RequestFacts(erasure_request_id=req.erasure_request_id, bank_id=req.bank_id, origin="console", excluded=[], tell_tries=0)
            db.add(row)
        over = req.deadline <= at
        if row.overdue_at or (row.warned_at and not over):
            continue
        row.warned_at = row.warned_at or at
        if over:
            row.overdue_at = at
        waits = {"requested": "It still waits for approval.", "blocked_by_hold": "A legal hold blocks it.", "failed": "It has failed and must be started again.",
                 "completed": "Our copies are erased."}
        places = unanswered.get(req.erasure_request_id, 0)
        rest = f" {places} place(s) outside this product are not confirmed yet." if places else ""
        tell(db, bank_id=req.bank_id, sub_tenant_id=req.sub_tenant_id, kind="erasure_overdue" if over else "erasure_deadline_near",
             severity="critical" if over else "high", title="The deadline of an erasure has passed" if over else "The deadline of an erasure is near",
             message=f"Request {req.erasure_request_id} {'was' if over else 'is'} due on {req.deadline:%d %B %Y}. {waits.get(req.status, 'It is still running.')}{rest}",
             context={"erasure_request_id": str(req.erasure_request_id), "deadline": req.deadline.isoformat()})
        count += 1
    db.commit()
    return count
