"""Everything the policy service keeps in memory, in one document per customer."""
from __future__ import annotations

import hashlib
from typing import Any, Dict, Optional
from uuid import UUID

from sqlalchemy.orm import Session, selectinload

from app.models.auth import User
from app.models.platform import Agent, ColumnTag, LakeTableStat, ModuleSetting, Policy, TableRule
from app.services.platform import access_tools, directories, residency_routing, upkeep_copies
from app.services.platform.evidence import canonical


def _mine(query, model, bank_id: Optional[UUID]):
    return query.filter(model.bank_id.is_(None) if bank_id is None else model.bank_id == bank_id)


def _like_its_table(copy: Dict[str, Any], table: Dict[str, Any]) -> None:
    copy["region"] = copy["region"] or table["region"]
    for column, tags in table["tags"].items():
        copy["tags"][column] = sorted({*copy["tags"].get(column, []), *tags})


def build(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    def rows(model):
        return _mine(db.query(model), model, bank_id).all()

    enabled = {m.module: m.options for m in rows(ModuleSetting) if m.enabled}
    tables: Dict[str, Dict[str, Any]] = {}

    def table(ref: str) -> Dict[str, Any]:
        return tables.setdefault(ref, {"region": None, "tags": {}, "stats": None})

    for rule in rows(TableRule):
        table(rule.table_ref)["region"] = rule.region
    for tag in rows(ColumnTag):
        # Suggestions count too: until a person says "none", a suspected column is treated as personal.
        table(tag.table_ref)["tags"].setdefault(tag.column_name.lower(), []).append(tag.tag)
    for stat in rows(LakeTableStat):
        table(stat.table_ref)["stats"] = {
            "rows": stat.row_count, "bytes": stat.total_bytes, "column_bytes": stat.column_bytes,
            "partition_columns": stat.partition_columns, "measured_at": stat.measured_at.isoformat(),
        }
    upkeep_copies.inherit(db, bank_id, tables, _like_its_table, lambda: {"region": None, "tags": {}, "stats": None})
    for entry in tables.values():
        for tags in entry["tags"].values():
            tags.sort()

    users = _mine(db.query(User).options(selectinload(User.roles)), User, bank_id).all()
    body = {
        "bank_id": str(bank_id) if bank_id else None,
        "policies": sorted(
            ({"id": str(p.policy_id), "version": p.version, "module": p.module, "name": p.name,
              "mode": p.mode, "scope": p.scope, "rule": p.rule}
             for p in rows(Policy) if p.mode != "off" and p.module in enabled), key=lambda p: p["id"]),
        "options": enabled,
        "tables": tables,
        "users": sorted(({"id": str(u.user_id), "username": u.username, "email": u.email,
                          "roles": sorted(r.role_name for r in u.roles if r.is_active)} for u in users if u.is_active),
                        key=lambda u: u["id"]),
        "agents": sorted(({"id": str(a.agent_id), "subject": a.external_subject, "name": a.name,
                           "owner": str(a.owner_user_id)} for a in rows(Agent) if a.status == "active"),
                         key=lambda a: a["id"]),
        # Apart from "agents": an older policy service would take them for active ones.
        "disabled_agents": sorted(a.external_subject for a in rows(Agent) if a.status != "active"),
        "directory": directories.for_bundle(db, bank_id),
    }
    if "access" in enabled and access_tools.watched(enabled["access"]):
        body["tools"] = access_tools.for_bundle(db, bank_id)
    if "residency" in enabled and residency_routing.mode(enabled["residency"]) != "off":
        body["table_regions"] = residency_routing.table_regions(db, bank_id)
    body["etag"] = hashlib.sha256(canonical(body).encode("utf-8")).hexdigest()
    return body
