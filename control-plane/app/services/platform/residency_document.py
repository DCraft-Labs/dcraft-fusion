"""An assessment as one HTML file without scripts, which a browser prints and Word opens."""
from __future__ import annotations

from html import escape
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.governance import TransferAssessment
from app.services.platform.access_tables import mine
from app.services.platform.residency_assessments import CHECKED, NOTE, QUESTIONS, Refused, _names

_STYLE = ("body{font:11pt/1.5 system-ui,sans-serif;max-width:46rem;margin:2rem auto;padding:0 1rem;color:#111}h1{font-size:18pt}h2{font-size:13pt;margin-top:1.6rem}"
          "table{border-collapse:collapse;width:100%}th,td{border:1px solid #bbb;padding:.35rem .5rem;text-align:left;vertical-align:top;overflow-wrap:anywhere}"
          "th{width:32%}.note{border:1px solid #b45309;padding:.6rem .8rem}p{white-space:pre-wrap}")
_STATE = {"draft": "Draft, not approved", "asked": "Waits for approval", "approved": "Approved", "replaced": "Replaced by a newer one"}


def _list(values: Optional[List[str]], most: int = 200) -> str:
    values = [str(v) for v in values or []]
    more = f"<br>and {len(values) - most} more" if len(values) > most else ""
    return "<br>".join(escape(v) for v in values[:most]) + more if values else "none known"


def _where(facts: Dict[str, Any], side: str) -> str:
    countries = [c.upper() for c in facts[f"{side}_countries"] if c != "?"]
    return f"{escape(facts[side])}<br>Region: {_list(facts[f'{side}_regions']) if facts[f'{side}_regions'] else 'not known'}<br>Country: {_list(countries) if countries else 'not known'}"


def export(db: Session, bank_id: Optional[UUID], ident: UUID) -> str:
    a = mine(db.query(TransferAssessment), TransferAssessment, bank_id).filter(TransferAssessment.transfer_assessment_id == ident).first()
    if a is None:
        raise Refused(404, "Not found")
    f, names = a.facts, _names(db, a.written_by, a.approved_by)
    who = lambda i: escape(names.get(i, "a deleted person")) if i else "nobody"  # noqa: E731
    head = [("State", _STATE[a.state]), ("Written by", who(a.written_by)), ("Approved by", who(a.approved_by) + (f", {a.approved_at:%Y-%m-%d %H:%M} UTC" if a.approved_at else "")),
            ("Review on", a.review_on.isoformat()), ("Number", str(a.transfer_assessment_id))]
    if a.remark:
        head.append(("Remark", escape(a.remark)))
    facts = [("Connection", escape(f["connection"])), ("From", _where(f, "from")), ("To", _where(f, "to")),
             ("Leaves the country", {True: "yes", False: "no", None: "not known"}[f["crosses_border"]]), ("Tables", _list(f["tables"])),
             ("Personal columns", _list(f["personal_columns"])), ("Kinds of data", _list(f["kinds"])),
             ("Columns nobody checked", "not known how many" if f["unchecked"] is None else str(f["unchecked"])),
             ("Hidden by our steps", _list(f["hidden"])), ("Encryption keys", _list(f["keys"])),
             ("Residency rules", "allow it" if f["allowed"] else escape(f["reason"]))] if f else []

    def table(rows: List[tuple]) -> str:
        return "<table>" + "".join(f"<tr><th>{k}</th><td>{v}</td></tr>" for k, v in rows) + "</table>"
    answers = "".join(f"<h2>{escape(q)}</h2><p>{escape(a.answers.get(k) or 'Not answered')}</p>" for k, q, _ in QUESTIONS)
    known = f"<p>Worked out from the connection on {a.asked_at:%Y-%m-%d}.</p>{table(facts)}" if f else "<p>They are added when the approval is asked for.</p>"
    return (f'<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Transfer assessment</title><style>{_STYLE}</style></head><body>'
            f'<h1>Transfer assessment</h1><p class="note">{escape(NOTE)} Questions last compared with public guidance on {CHECKED}.</p>{table(head)}'
            f"<h2>Facts</h2>{known}{answers}</body></html>")
