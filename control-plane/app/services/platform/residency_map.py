"""Where personal data is stored and which engines may read it. The policy service decides."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session, selectinload

from app.models.auth import User
from app.models.platform import ModuleSetting, Policy, TableRule
from app.services.platform import access_findings, access_tables, policyd, residency_places, upkeep_destinations
from app.services.platform.access_findings import Found, shorten
from app.services.platform.access_tables import mine

KINDS = ("engine_outside_region", "stored_outside_region")


def setting(db: Session, bank_id: Optional[UUID], lock: bool = False) -> Optional[ModuleSetting]:
    query = mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.module == "residency")
    return (query.populate_existing().with_for_update() if lock else query).first()


def engines(row: Optional[ModuleSetting]) -> List[Dict[str, Any]]:
    """The regions as saved. Entries that cannot be read are left out, as the policy service does."""
    saved = ((row.options if row else None) or {}).get("engines")
    return [{"engine": e["engine"].strip().lower(), "region": e["region"].strip(),
             **({"serves": e["serves"]} if isinstance(e.get("serves"), list) and e["serves"] else {})}
            for e in (saved if isinstance(saved, list) else [])
            if isinstance(e, dict) and all(isinstance(e.get(k), str) and e[k].strip() for k in ("engine", "region"))]


def _people(db: Session, bank_id: Optional[UUID]) -> List[str]:
    """One active person for each group of people a residency rule names. Rules for agents only
    also depend on where the agent runs, so they are left out here."""
    users = (mine(db.query(User).options(selectinload(User.roles)), User, bank_id)
             .filter(User.is_active.is_(True)).order_by(User.created_at).all())
    policies = mine(db.query(Policy), Policy, bank_id).filter(Policy.module == "residency", Policy.mode != "off")
    chosen: Dict[str, None] = {}
    for subject in {s for p in policies for s in (p.scope or {}).get("subjects") or ["*"]}:
        kind, _, name = subject.partition(":")
        for u in users:
            if (subject == "*" or (kind == "user" and name in ("*", str(u.user_id)))
                    or (kind == "role" and any(name in ("*", r.role_name) for r in u.roles if r.is_active))):
                chosen[f"user:{u.user_id}"] = None
                break
    return sorted(chosen)


def _verdict(answers: List[Dict[str, Any]]) -> Dict[str, Any]:
    """Strictest answer over all people. A rule in watch mode counts, but is told apart."""
    for a in answers:
        if a["decision"] == "deny":
            return {"allowed": False, "enforced": True, "reason": a.get("reason") or ""}
    for a in answers:
        for w in a.get("watched") or []:
            if w["decision"] == "deny":
                return {"allowed": False, "enforced": False, "reason": w.get("reason") or ""}
    return {"allowed": True, "enforced": False, "reason": ""}


def _stored(db: Session, bank_id: Optional[UUID], tables: Dict[str, access_tables.TableFacts]) -> Dict[str, List[str]]:
    """The regions of each table: of its destination, or else what a person typed for the table, as for copies."""
    lake, known = upkeep_destinations.lake_tables(db, bank_id), residency_places.saved(db, bank_id)
    where = {ref: place["destination_id"] for ref, place in lake.items()}
    for rule in mine(db.query(TableRule), TableRule, bank_id):
        where[rule.table_ref] = upkeep_destinations.place_of(rule, lake, db)["destination_id"]
    out = {ref: residency_places.regions(known.get(f"destination:{where.get(ref)}")) or [r for r in [t.region] if r] for ref, t in tables.items()}
    return {ref: regions for ref, regions in out.items() if regions}


def build(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    """One row per table. Raises ``Unavailable``."""
    tables = access_tables.load(db, bank_id)
    places = engines(setting(db, bank_id))
    people = _people(db, bank_id)
    asked = [(ref, e["engine"]) for ref in tables for e in places]
    answers = policyd.ask(bank_id, [
        {"who": who, "action": "query", "engine": engine, "tables": [{"ref": ref, "columns": tables[ref].columns}]}
        for ref, engine in asked for who in people], "residency")
    n = len(people)
    verdicts = {place: _verdict(answers[i * n:(i + 1) * n]) for i, place in enumerate(asked)}
    kept = _stored(db, bank_id, tables)
    stored = dict(zip(kept, policyd.may_copy(bank_id, [
        {"refs": [ref], "columns": tables[ref].columns, "places": [{"name": "the table", "regions": regions}]}
        for ref, regions in kept.items()])))
    return [{"table_ref": ref, "region": t.region, "regions": kept.get(ref, []), "personal_columns": len(t.tagged("personal")),
             "unchecked_columns": t.unchecked,
             "stored": _verdict([stored[ref]]) if ref in stored else None,
             "engines": [{**e, **verdicts[ref, e["engine"]]} for e in places]} for ref, t in tables.items()]


def refresh_findings(db: Session, bank_id: Optional[UUID]) -> Dict[str, int]:
    """Joins the caller's transaction. Raises ``Unavailable``."""
    found: List[Found] = []
    for row in build(db, bank_id):
        ref = row["table_ref"]
        bad = [e for e in row["engines"] if not e["allowed"]]
        if bad:
            # Under an enforced rule the query is refused. Under a watched one the data leaves.
            found.append(Found(
                kind="engine_outside_region", severity="low" if all(e["enforced"] for e in bad) else "high",
                subject=ref, title=f"{ref} may not be read by {', '.join(e['engine'] for e in bad[:5])}",
                detail={"engines": shorten(bad), "personal_columns": row["personal_columns"],
                        "unchecked_columns": row["unchecked_columns"]}))
        stored = row["stored"]
        if stored and not stored["allowed"]:
            found.append(Found(
                kind="stored_outside_region", severity="high", subject=ref,
                title=f"{ref} is stored in {' or '.join(row['regions'])}, outside its allowed regions",
                detail={"region": " or ".join(row["regions"]), "reason": stored["reason"],
                        "personal_columns": row["personal_columns"], "unchecked_columns": row["unchecked_columns"]}))
    return access_findings.sync(db, bank_id, "residency", KINDS, found)
