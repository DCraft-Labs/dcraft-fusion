"""Rules to start from for some privacy laws. Help, not legal advice: a person reads each one,
chooses, and switches it on. New rules only watch."""
from __future__ import annotations

from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.platform import ModuleSetting, Policy
from app.schemas.platform import PolicyIn
from app.services.platform.access_tables import mine

CHECKED = "2026-12-25"  # when the texts were last compared with public sources
NOTE = ("These rules are a starting point, not legal advice. They do not make you compliant. "
        "Which law applies, and what it asks of you, is for your own lawyer or data protection officer to decide.")
COPIES = {"subjects": ["*"], "tables": ["*"], "engines": [], "tools": []}
AGENTS = {"subjects": ["agent:*"], "tables": ["*"], "engines": [], "tools": ["*"]}
MASK_AGENTS = {"effect": "mask", "tags": ["personal", "sensitive"], "columns": [], "mask_type": "REDACT"}


def _stay(*regions: str, tags=("personal", "sensitive")) -> Dict[str, Any]:
    return {"tags": list(tags), "allowed_regions": list(regions), "effect": "deny", "pause_running": False}


def _rule(key: str, module: str, name: str, scope: Dict[str, Any], rule: Dict[str, Any], law: str, why: str, check: str) -> Dict[str, Any]:
    return {"key": key, "module": module, "name": name, "scope": scope, "rule": rule, "law": law, "why": why, "check": check}


PACKS: List[Dict[str, Any]] = [
    {"id": "gdpr", "title": "GDPR", "where": "European Union, Iceland, Liechtenstein, Norway",
     "about": "Personal data may leave the European Economic Area only on one of the grounds in chapter V.",
     "rules": [
         _rule("gdpr-transfer", "residency", "GDPR: personal data stays in the EEA or in a country with an adequacy decision", COPIES,
               _stay("area:eea", "area:adequate"), "GDPR, articles 44 to 46",
               "In these countries no further ground for the transfer is needed.",
               "The United States is not in the list, because its decision covers only companies in the Data Privacy Framework. If your "
               "provider takes part, or you have standard contractual clauses, add that region. The list of countries can change."),
         _rule("gdpr-agents", "access", "GDPR: AI agents see personal data masked", AGENTS, MASK_AGENTS, "GDPR, articles 5(1)(c), 25 and 32",
               "Only the data that a purpose needs should be used.", "Agents that need some of these values want a rule of their own."),
     ]},
    {"id": "dpdp", "title": "DPDP Act", "where": "India",
     "about": "Transfers out of India are allowed except to places the government restricts. Stricter rules of a sector stay in force. "
              "Most duties of the 2025 rules start in May 2027.",
     "rules": [
         _rule("dpdp-payments", "residency", "India: payment data stays in India", COPIES, _stay("country:in", tags=("financial",)),
               "Reserve Bank of India, Storage of Payment System Data, April 2018",
               "Payment system operators must keep the data of payments only in India.",
               "Needed only if you or your customers run or take part in a payment system. It looks at columns tagged financial, so tag them first."),
         _rule("dpdp-personal", "residency", "India: personal data stays in India", COPIES, _stay("country:in"),
               "DPDP Act 2023, section 16; DPDP Rules 2025",
               "A careful choice, not a general duty: it keeps you safe if the government restricts more places or data.",
               "The rules let the government name data that significant data fiduciaries must keep in India. Look for current notifications."),
         _rule("dpdp-agents", "access", "India: AI agents see personal data masked", AGENTS, MASK_AGENTS, "DPDP Act 2023, sections 6 and 8(5)",
               "Data may be used only for what people agreed to, and must be protected.", "Agents that need some of these values want a rule of their own."),
     ]},
    {"id": "pipl", "title": "PIPL", "where": "China (mainland)",
     "about": "Personal data may leave mainland China after a security assessment, a filed standard contract or a certification, unless an exemption holds.",
     "rules": [
         _rule("pipl-transfer", "residency", "China: personal data stays in mainland China", COPIES, _stay("country:cn"), "PIPL, articles 38 to 40",
               "Every copy outside needs one of the three ways first. Hong Kong, Macau and Taiwan count as outside.",
               "After an approved transfer, add the region it covers. Amounts and exemptions are in the provisions of March 2024."),
         _rule("pipl-agents", "access", "China: AI agents see personal data masked", AGENTS, MASK_AGENTS, "PIPL, articles 6 and 51",
               "Only the least data that a purpose needs should be used.", "Agents that need some of these values want a rule of their own."),
     ]},
    {"id": "us", "title": "United States", "where": "States with privacy laws, such as California; and one federal rule",
     "about": "State laws do not forbid copies abroad. They limit how sensitive data is used. A federal rule limits access to large amounts "
              "of sensitive data from some countries.",
     "rules": [
         _rule("us-concern", "residency", "US: personal data does not go to countries of concern", COPIES,
               _stay("not:country:cn", "not:country:hk", "not:country:mo", "not:country:cu", "not:country:ir", "not:country:kp", "not:country:ru", "not:country:ve"),
               "Data Security Program of the Department of Justice, 28 CFR part 202",
               "Large amounts of sensitive personal data of people in the US may not reach China with Hong Kong and Macau, Cuba, Iran, North Korea, Russia or Venezuela.",
               "The rule is also about persons and companies tied to these countries, wherever they are. This rule sees only regions."),
         _rule("us-agents", "access", "US: AI agents see personal data masked", AGENTS, MASK_AGENTS,
               "California Consumer Privacy Act, sections 1798.100(c) and 1798.121",
               "Use should be in proportion to the purpose, and people may limit the use of sensitive data.",
               "Other states have similar laws with their own limits. Look at the ones where your customers live."),
     ]},
]


class Unknown(Exception):
    """No such pack or rule."""


def listed(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    """The packs, and which of their rules the customer already has."""
    have = {(p.module, p.name): p for p in mine(db.query(Policy), Policy, bank_id).filter(Policy.module.in_(("access", "residency")))}
    on = {m.module for m in mine(db.query(ModuleSetting), ModuleSetting, bank_id).filter(ModuleSetting.enabled.is_(True))}

    def shown(rule: Dict[str, Any]) -> Dict[str, Any]:
        row = have.get((rule["module"], rule["name"]))
        return {**rule, "module_on": rule["module"] in on, "policy_id": row.policy_id if row else None, "mode": row.mode if row else None}

    return {"note": NOTE, "checked": CHECKED, "packs": [{**p, "rules": [shown(r) for r in p["rules"]]} for p in PACKS]}


def add(db: Session, bank_id: Optional[UUID], pack_id: str, keys: List[str], created_by: UUID) -> List[Policy]:
    """Create the chosen rules, watching only. One the customer has already is left alone. Joins the caller's transaction."""
    pack = next((p for p in PACKS if p["id"] == pack_id), None)
    rules = {r["key"]: r for r in pack["rules"]} if pack else {}
    if not pack or any(k not in rules for k in keys):
        raise Unknown(pack_id)
    out = []
    for key in dict.fromkeys(keys):
        rule = rules[key]
        if mine(db.query(Policy.policy_id), Policy, bank_id).filter(Policy.module == rule["module"], Policy.name == rule["name"]).first():
            continue
        body = PolicyIn(module=rule["module"], name=rule["name"], scope=rule["scope"], rule=rule["rule"], mode="watch")
        row = Policy(**body.model_dump(), version=1, bank_id=bank_id, created_by=created_by)
        db.add(row)
        out.append(row)
    db.flush()
    return out
