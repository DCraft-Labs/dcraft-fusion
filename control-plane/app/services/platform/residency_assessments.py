"""Transfer assessments: why personal data may leave a country, answered by one person and approved by another.

The facts come from the register of transfers and are kept as they were when the approval was asked for. When they change
later, or the review date comes, the assessment has to be looked at again and an alert says so.
"""
from __future__ import annotations

import hashlib
import json
from datetime import date, datetime, timedelta, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.auth import User
from app.models.connection import Connection, Stream
from app.models.governance import TransferAssessment as Assessment
from app.models.platform import ModuleSetting
from app.models.source_destination import Destination
from app.services.platform import access_alerts, evidence, residency_keys, residency_register
from app.services.platform.access_tables import mine
from app.services.platform.privacy_tables import steps_of

ALERT, SOON, LONGEST = "transfer_assessment_due", timedelta(days=14), timedelta(days=3 * 365)
CHECKED = "2026-12-26"  # when the questions were last compared with public guidance
NOTE = ("This is a template and not legal advice. The questions follow the usual steps of a transfer impact assessment. "
        "A lawyer or your data protection officer must check them and the answers, and decide which law applies.")
# key, question, help
QUESTIONS = (
    ("purpose", "Why is the data sent there?", "What the copy is for, and why it cannot stay where it is."),
    ("recipient", "Who receives it?", "The company that runs the destination, and in which role: on your behalf or for itself."),
    ("onward", "Who does the recipient pass it on to?", "Its own suppliers and their countries. Write none if there are none."),
    ("legal_basis", "On which legal basis?", "For example contract or consent."),
    ("safeguard", "Which safeguard covers the transfer?", "For example an adequacy decision, or standard contractual clauses with their date."),
    ("laws", "Can authorities there get at the data?", "Laws and practice in that country, and whether the recipient can refuse. This needs a lawyer."),
    ("measures", "What else protects the data?", "Such as encryption, who holds the keys, tokens in the place of values, and who has access."),
    ("risk", "What can still go wrong for the people concerned?", "What remains after the measures, and how likely it is."),
    ("conclusion", "Is the transfer acceptable?", "Your conclusion and any conditions."),
)
FROM_REGISTER = ("purpose", "recipient", "legal_basis", "safeguard")
_HIDES = {"token": "stored as tokens", "hash": "stored as hashes", "keyed_hash": "stored as hashes with a key", "null": "left empty", "redact": "left empty",
          "last4": "only the last 4 characters", "first4": "only the first 4 characters", "email": "only the first letter and the domain"}


class Refused(Exception):
    def __init__(self, code: int, text: str):
        super().__init__(text)
        self.code = code


def _now() -> datetime:
    return datetime.now(timezone.utc)


def _hidden(db: Session, connection_id: UUID) -> List[str]:
    """Columns that our steps hide. A later step could still write the clear value elsewhere, so this is only what each mask does."""
    out = set()
    for stream in db.query(Stream).filter(Stream.connection_id == connection_id, Stream.is_enabled.is_(True)):
        for step in steps_of(stream):
            if step.get("type") == "mask":
                how = _HIDES.get(str(step.get("strategy") or "last4"), "left empty")
                out.add(f"{stream.destination_table_name or stream.source_table_name}.{step.get('output_column') or step.get('column')}: {how}".lower())
    return sorted(out)


def _keys(db: Session, bank_id: Optional[UUID], connection_id: UUID) -> List[str]:
    dest = db.query(Destination.destination_id).join(Connection, Connection.destination_id == Destination.destination_id).filter(
        Connection.connection_id == connection_id).scalar()
    return [f"{k.name}: {k.region or k.country or 'region not known'}{'' if k.proven else ' (not proven)'}"
            for k in residency_keys.every(db, bank_id, residency_keys.rule(db, bank_id)) if k.in_use and k.destination_id in (None, dest)]


def facts_of(db: Session, bank_id: Optional[UUID], row: Dict[str, Any]) -> Dict[str, Any]:
    keep = ("connection", "tables", "personal_columns", "kinds", "unchecked", "from", "from_regions", "from_countries", "to", "to_regions", "to_countries",
            "crosses_border", "allowed", "reason")
    return {**{k: row[k] for k in keep}, "hidden": _hidden(db, row["connection_id"]), "keys": _keys(db, bank_id, row["connection_id"])}


def fingerprint(facts: Dict[str, Any]) -> str:
    """Of what an approval depends on: other personal data, another place, or less protection needs another look."""
    parts = {k: facts[k] for k in ("personal_columns", "kinds", "from_regions", "to_regions", "hidden", "keys")}
    parts["unchecked"] = facts["unchecked"] != 0  # columns nobody decided on may be personal
    return hashlib.sha256(json.dumps(parts, sort_keys=True).encode()).hexdigest()


def needed(row: Dict[str, Any]) -> bool:
    """Personal data that leaves the country, or may: what nobody knows counts as yes."""
    return row["crosses_border"] is not False and (bool(row["personal_columns"]) or row["unchecked"] is None or row["unchecked"] > 0)


def _of(db: Session, bank_id: Optional[UUID], *states: str) -> Dict[tuple, Assessment]:
    return {(a.connection_id, a.place): a for a in mine(db.query(Assessment), Assessment, bank_id).filter(Assessment.state.in_(states))}


def _state(db: Session, bank_id: Optional[UUID], row: Dict[str, Any], approved: Optional[Assessment]) -> str:
    if approved is None:
        return "none"
    if approved.fingerprint != fingerprint(facts_of(db, bank_id, row)):
        return "changed"
    today = _now().date()
    return "overdue" if approved.review_on <= today else "soon" if approved.review_on <= today + SOON else "approved"


def listed(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """Every transfer that needs an assessment or has one. Raises ``policyd.Unavailable``."""
    approved, open_ = _of(db, bank_id, "approved"), _of(db, bank_id, "draft", "asked")
    out = []
    for row in residency_register.build(db, bank_id):
        at = (row["connection_id"], row["place"])
        a, o = approved.get(at), open_.get(at)
        if needed(row) or a or o:
            out.append({**{k: row[k] for k in ("connection_id", "connection", "place", "from", "from_countries", "to", "to_countries", "personal_columns", "kinds", "unchecked")},
                        "needed": needed(row), "state": _state(db, bank_id, row, a), "review_on": a.review_on if a else None,
                        "approved_id": a.transfer_assessment_id if a else None, "open": o.state if o else None})
    return out


def _transfer(db: Session, bank_id: Optional[UUID], connection_id: UUID, place: str) -> Dict[str, Any]:
    row = next((r for r in residency_register.build(db, bank_id) if (r["connection_id"], r["place"]) == (connection_id, place)), None)
    if row is None:
        raise Refused(404, "This connection does not send data there")
    return row


def _names(db: Session, *ids: Optional[UUID]) -> Dict[UUID, str]:
    return {u.user_id: u.username for u in db.query(User).filter(User.user_id.in_([i for i in ids if i]))}


def one(db: Session, bank_id: Optional[UUID], connection_id: UUID, place: str, user_id: UUID) -> Dict[str, Any]:
    """The form: the facts as they are now, and the answers so far. The first ones come from the register."""
    row = _transfer(db, bank_id, connection_id, place)
    rows = mine(db.query(Assessment), Assessment, bank_id).filter(Assessment.connection_id == connection_id, Assessment.place == place).order_by(Assessment.created_at.desc()).all()
    now_ = next((a for a in rows if a.state in ("draft", "asked")), None)
    last = now_ or next((a for a in rows if a.state == "approved"), None)
    answers = {**{k: row[k] or "" for k in FROM_REGISTER}, **(last.answers if last else {})}
    names = _names(db, *(i for a in rows for i in (a.written_by, a.approved_by)))
    return {"facts": facts_of(db, bank_id, row), "note": NOTE, "questions": [{"key": k, "question": q, "help": h, "answer": answers.get(k) or ""} for k, q, h in QUESTIONS],
            "review_on": now_.review_on if now_ else (_now().date() + timedelta(days=365)), "open_id": now_.transfer_assessment_id if now_ else None,
            "open": now_.state if now_ else None, "remark": now_.remark if now_ else None,
            "may_decide": bool(now_ and now_.state == "asked" and str(user_id) not in now_.writers),
            "history": [{"transfer_assessment_id": a.transfer_assessment_id, "state": a.state, "written_by": names.get(a.written_by, "a deleted person"),
                         "approved_by": names.get(a.approved_by, "a deleted person") if a.approved_by else None, "approved_at": a.approved_at, "review_on": a.review_on}
                        for a in rows if a.state in ("approved", "replaced")]}


def write(db: Session, bank_id: Optional[UUID], connection_id: UUID, place: str, answers: Dict[str, str], review_on: date, user_id: UUID) -> Assessment:
    """Saves the draft. What waits for approval becomes a draft again. Joins the caller's transaction."""
    today = _now().date()
    if not today < review_on <= today + LONGEST:
        raise Refused(422, "The review date must be after today and at most three years away")
    _transfer(db, bank_id, connection_id, place)
    db.query(Connection.connection_id).filter(Connection.connection_id == connection_id).with_for_update().first()  # one draft, also for two people at once
    a = mine(db.query(Assessment), Assessment, bank_id).filter(Assessment.connection_id == connection_id, Assessment.place == place,
                                                              Assessment.state.in_(("draft", "asked"))).with_for_update().first()
    if a is None:
        a = Assessment(bank_id=bank_id, created_by=user_id, connection_id=connection_id, place=place, writers=[])
        db.add(a)
    a.state, a.answers, a.review_on, a.written_by = "draft", {k: answers.get(k, "").strip() for k, _, _ in QUESTIONS}, review_on, user_id
    a.writers = sorted({*a.writers, str(user_id)})
    a.facts, a.fingerprint, a.asked_at = {}, None, None
    db.flush()
    return a


def _open(db: Session, bank_id: Optional[UUID], ident: UUID, state: str) -> Assessment:
    a = mine(db.query(Assessment), Assessment, bank_id).filter(Assessment.transfer_assessment_id == ident).with_for_update().first()
    if a is None:
        raise Refused(404, "Not found")
    if a.state != state:
        raise Refused(409, "Somebody changed this meanwhile. Load it again")
    return a


def ask(db: Session, bank_id: Optional[UUID], ident: UUID, user_id: UUID) -> Assessment:
    a = _open(db, bank_id, ident, "draft")
    missing = [q for k, q, _ in QUESTIONS if not a.answers.get(k)]
    if missing:
        raise Refused(422, f"Not answered yet: {' '.join(missing)}")
    a.facts = facts_of(db, bank_id, _transfer(db, bank_id, a.connection_id, a.place))
    a.fingerprint, a.state, a.asked_at, a.remark = fingerprint(a.facts), "asked", _now(), None
    _log(db, a, user_id, "asked")
    return a


def decide(db: Session, bank_id: Optional[UUID], ident: UUID, approve: bool, remark: str, user_id: UUID) -> Assessment:
    a = _open(db, bank_id, ident, "asked")
    if str(user_id) in a.writers:
        raise Refused(409, "Somebody who did not write in it has to decide")
    if not approve:
        a.state, a.remark = "draft", remark or None
        _log(db, a, user_id, "sent back")
        return a
    if fingerprint(facts_of(db, bank_id, _transfer(db, bank_id, a.connection_id, a.place))) != a.fingerprint:
        raise Refused(409, "The data, the place or its protection changed since the approval was asked for. Send it back, so that the answers can be checked again")
    if a.review_on <= _now().date():
        raise Refused(409, "The review date has passed. Send it back for another one")
    mine(db.query(Assessment), Assessment, bank_id).filter(Assessment.connection_id == a.connection_id, Assessment.place == a.place,
                                                          Assessment.state == "approved").update({"state": "replaced"}, synchronize_session="fetch")
    a.state, a.approved_by, a.approved_at, a.remark = "approved", user_id, _now(), remark or None
    db.flush()
    _log(db, a, user_id, "approved")
    return a


def _log(db: Session, a: Assessment, who: UUID, action: str) -> None:
    """With a hash of the text, so that nobody can change an approved one unseen."""
    text = json.dumps({"answers": a.answers, "facts": a.facts}, sort_keys=True, default=str)
    evidence.append(db, bank_id=a.bank_id, actor=f"user:{who}", kind="transfer_assessment", subject=f"connection:{a.connection_id}",
                    body={"id": str(a.transfer_assessment_id), "place": a.place, "action": action, "review_on": a.review_on.isoformat(),
                          "sha256": hashlib.sha256(text.encode()).hexdigest()})


def look(db: Session, bank_id: Optional[UUID]) -> None:
    """One alert for all that need a look. Missing ones count only when somebody asked for that. Commits."""
    module = mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "residency").first()
    every = bool(module and (module.options or {}).get("assessments_needed"))
    says = {"overdue": "the review date has passed", "soon": "the review date is near", "changed": "the data, the place or its protection changed", "none": "there is none"}
    bad = [r for r in listed(db, bank_id) if r["state"] in ("overdue", "soon", "changed") or every and r["needed"] and r["state"] == "none"] if module and module.enabled else []
    key = str(bank_id or "-")
    if bad:
        access_alerts.raise_(db, ALERT, key, bank_id=bank_id, severity="error" if any(r["state"] == "overdue" for r in bad) else "warning",
                             title=f"{len(bad)} transfer{'s' * (len(bad) != 1)} of personal data need{'s' * (len(bad) == 1)} an assessment",
                             message="\n".join(["Look at them under Residency, Assessments.", *(f"{r['connection']} to {r['to']}: {says[r['state']]}" for r in bad[:20])]),
                             context={"transfers": len(bad)})
    else:
        access_alerts.close(db, ALERT, key, "Every transfer has a valid assessment")
    db.commit()
