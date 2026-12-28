"""The roles that every installation has. A person may have several. Without them only administrators could do anything."""
from __future__ import annotations

from typing import Dict, Tuple

from sqlalchemy.orm import Session

from app.models.auth import Permission, Role

_ALERTS = ("alerts:create", "alerts:update", "alerts:delete")
_READ = ("sources:read", "connections:read")
_WRITE = tuple(f"{what}:{do}" for what in ("sources", "destinations", "connections") for do in ("create", "update", "delete"))

# name: what people see, what it allows, its level, its permissions
ROLES: Dict[str, Tuple[str, str, str, Tuple[str, ...]]] = {
    "viewer": ("Viewer", "Looks at everything of the customer and changes nothing", "viewer", _READ),
    "editor": ("Editor", "Adds, changes and removes sources, destinations, connections and alerts", "user", _READ + _WRITE + _ALERTS),
    "rule_manager": ("Rule manager", "Decides on rules, tags, retention, budgets and data contracts", "user", _READ + ("platform:write",)),
    "erasure_requester": ("Erasure requester", "Asks for a person's data to be erased", "user", _READ + ("privacy:request",)),
    "erasure_approver": ("Erasure approver", "Approves erasures and legal holds that somebody else asked for", "user", _READ + ("privacy:approve",)),
}


def add_ready_roles(db: Session) -> int:
    """Add what is missing. A role of the same name that somebody made is left alone. Returns how many roles are new."""
    known = {p.permission_name: p for p in db.query(Permission)}
    for name in sorted({p for *_, names in ROLES.values() for p in names} - set(known)):
        resource, _, action = name.partition(":")
        known[name] = Permission(permission_name=name, display_name=f"{action.capitalize()} {resource}", resource=resource, action=action)
        db.add(known[name])
    roles, new = {r.role_name: r for r in db.query(Role)}, 0
    for name, (label, text, level, names) in ROLES.items():
        role = roles.get(name)
        if role is None:
            role = Role(role_name=name, display_name=label, description=text, role_level=level, is_active=True, is_system_role=True)
            db.add(role)
            new += 1
        elif not role.is_system_role:
            continue
        have = {p.permission_name for p in role.permissions}
        role.permissions.extend(known[p] for p in names if p not in have)
    return new
