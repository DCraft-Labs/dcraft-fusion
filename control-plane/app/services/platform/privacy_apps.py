"""Erasing a person in the applications of other vendors: what a place needs, and what a report of the worker means.

The connect service does the work, in platform-go/internal/outside/apps*.go, which names the vendors' documentation.
The steps are those of a source database: look, a second person approves the records found, erase exactly those, read
again. There is a way only where the vendor documents a call that really erases. Notion has none (its API only moves a
page to the bin), NetSuite removes personal information in its own screens or by SuiteScript, and SAP with its own
tools for blocking and destroying data: those stay "ask the person responsible", and the screen says so.
"""
from __future__ import annotations

import re
from datetime import timedelta
from typing import Any, Dict, List, Optional, Tuple

from cryptography.fernet import InvalidToken
from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest
from app.models.source_destination import Source
from app.services.platform import connect_settings, privacy, privacy_outside
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace
from app.services.platform.privacy_proof import source_kind
from app.utils import public_http

APPS = {"hubspot": "HubSpot", "stripe": "Stripe", "salesforce": "Salesforce", "atlassian": "Atlassian"}
NEEDS = {"hubspot": (), "stripe": (), "salesforce": ("url", "client_id"), "atlassian": ("org_id",)}
SWITCHES = {"stripe": ("redaction",)}
SECRET_IS = {"hubspot": "the token of a private app", "stripe": "a restricted key", "salesforce": "the client secret",
             "atlassian": "an API key of an organisation admin"}
SOURCES = ("hubspot", "stripe", "salesforce", "jira", "confluence")  # sources whose login must not be used here
NAME = re.compile(r"^[A-Za-z][A-Za-z0-9_]{0,79}$")  # of a Salesforce object or field
ORG = re.compile(r"^[A-Za-z0-9-]{1,64}$")
OWN_LOGIN = "Use a login of its own for erasing. The one that reads the source must not be able to delete"


def _not_the_source(db: Session, place: PrivacyPlace, way: str, settings: Dict[str, Any], password: str) -> None:
    from app.services.platform.privacy_setup import Refused
    for source in db.query(Source).filter(Source.bank_id == place.bank_id, Source.is_deleted.is_(False)):
        if source_kind(source) not in SOURCES:
            continue
        try:
            used = connect_settings.unseal(connect_settings.of(source.config) or {})
        except InvalidToken:
            raise Refused(f"The login of the source {source.source_name} cannot be read, so it cannot be told apart from this one")
        if password in used.values() or way == "salesforce" and used.get("client_id") == settings["client_id"]:
            raise Refused(OWN_LOGIN)


def save(db: Session, place: PrivacyPlace, way: str, given: Dict[str, Any], before: Dict[str, Any], old: Dict[str, Any]) -> Tuple[Dict[str, Any], Dict[str, str]]:
    """The settings and the secret of a place of this kind."""
    from app.services.platform.privacy_setup import Refused
    sent = given.get("settings") or {}
    unknown = set(sent) - {*NEEDS[way], *SWITCHES.get(way, ())}
    if unknown:
        raise Refused(f"unknown settings: {', '.join(sorted(unknown))}")
    settings: Dict[str, Any] = {k: str(sent.get(k) or "").strip() for k in NEEDS[way]}
    missing = [k for k, v in settings.items() if not v]
    if missing:
        raise Refused(f"Missing: {', '.join(missing)}")
    settings.update({k: bool(sent.get(k)) for k in SWITCHES.get(way, ())})
    items: List[Dict[str, Any]] = []
    if way == "salesforce":
        try:
            public_http.parse(settings["url"])
        except public_http.BlockedAddress as exc:
            raise Refused(str(exc))
        items = [{"name": str(i.get("name") or "").strip(), "column": str(i.get("column") or "").strip()} for i in given.get("items") or []]
        if not items or any(not NAME.match(i["name"]) or not NAME.match(i["column"]) for i in items):
            raise Refused("Name the objects and, for each, the field with the e-mail address")
    if way == "atlassian" and not ORG.match(settings["org_id"]):
        raise Refused("This is not the id of an organisation")
    same = all((before.get("settings") or {}).get(k) == settings[k] for k in NEEDS[way])
    password = (given.get("password") or "").strip() or (old.get("password") if same else None)
    if not password:
        raise Refused(f"Enter {SECRET_IS[way]}")
    if way == "stripe" and not password.startswith("rk_"):
        raise Refused("Use a restricted key (it starts with rk_), never the secret key of the account")
    _not_the_source(db, place, way, settings, password)
    return {"settings": settings, "items": items}, {"password": password}


def approval(row: PrivacyConfirmation) -> Dict[str, Any]:
    """The records a second person lets go: those of the last look, and those approved before."""
    if row.way not in APPS:
        return {}
    before, seen = row.facts.get("approved_ids") or {}, (row.facts.get("kept") or {}).get("seen") or {}
    return {"approved_ids": {name: sorted({*before.get(name, []), *seen.get(name, [])}) for name in {*before, *seen}}}


def _to_approve(db: Session, req: ErasureRequest, row: PrivacyConfirmation, parts: List[Dict[str, Any]], why: Optional[str]) -> None:
    row.state, row.next_at, row.approved_by, row.approved_at, row.error = "to_approve", None, None, None, why
    row.facts = {**row.facts, "parts": parts, "looked_at": privacy.now().isoformat()}
    records = sum(p["rows"] for p in parts if p["effect"] == "delete" and not p.get("stuck"))
    privacy_outside._alert(db, req, row, "Records in an application wait for approval", f"{row.name}: {records} record(s) of a person would be erased in "
                           f"{APPS[row.way]}. Someone other than the person who asked for the erasure has to look and approve.", "erasure_place_approval")


def collect(db: Session, req: ErasureRequest, row: PrivacyConfirmation, report: Dict[str, Any], before: str) -> None:
    """``before`` is the job that has ended: look, erase or check."""
    parts, blocked, now = report.get("parts") or [], report.get("blocked"), privacy.now()
    facts = {**row.facts, "notes": report.get("notes") or [], "kept": report.get("keep") or row.facts.get("kept")}
    if before == "erase" and not blocked:
        removed = {p["name"]: p for p in parts if p["rows"] and not p.get("stuck")}
        erased = [p for p in row.facts.get("erased") or [] if p["name"] not in removed] + list(removed.values())
        row.facts = {**facts, "erased": erased, "erased_at": now.isoformat()}
        privacy_outside._record(db, req, "place_erased", row, parts=[{k: p[k] for k in ("name", "rows", "effect")} for p in removed.values()])
    else:
        row.facts = {**facts, "parts": parts}
    if blocked:
        if before == "erase":
            _to_approve(db, req, row, parts, blocked)
        else:
            privacy_outside._stuck(db, req, row, blocked, None)
        return
    live = [p for p in parts if p["rows"] and p["effect"] == "delete" and not p.get("stuck")]
    hard = list(dict.fromkeys(p["stuck"] for p in parts if p.get("stuck")))
    later = [p for p in parts if p["rows"] and p["effect"] == "expires"]
    erased_before = row.facts.get("erased_at")
    if live and before != "erase":
        _to_approve(db, req, row, parts, "The person was there again after the records had been erased" if erased_before else None)
    elif hard:
        privacy_outside._stuck(db, req, row, " ".join(hard), "erase" if erased_before else "look")
    elif before == "erase":
        row.state = "check"
    elif later:
        until = privacy_outside._until(later) or now + timedelta(days=1)
        row.state, row.error, row.next_at = "waiting", None, max(now + timedelta(hours=1), min(until, now + timedelta(days=1)))
    else:
        privacy_outside.done(db, req, row, "removed" if erased_before else "not_there", checked=True)
