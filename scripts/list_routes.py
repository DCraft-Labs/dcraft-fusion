#!/usr/bin/env python3
"""Writes contract/routes.md from the routes of the control plane, so the list cannot be out of date.

    APP_ENV=test python3 scripts/list_routes.py

tests/unit/test_route_list.py fails when somebody changed a route without running this.
"""
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "control-plane"))
PREFIX = "/api/v1"
SIGNED_IN, WORKER = "signed in", "worker secret"


def _needs(dependant):
    """The rights that a route asks for, read from the functions it depends on."""
    found = set()
    for part in dependant.dependencies:
        call = part.call
        name = getattr(call, "__qualname__", "")
        if name.startswith(("require_permission.", "require_any_permission.", "require_all_permissions.", "require_role.")):
            held = [c.cell_contents for c in call.__closure__ or ()]
            texts = [t for h in held for t in (h if isinstance(h, (list, tuple, set)) else [h]) if isinstance(t, str)]
            found.add(" or ".join(f"`{t}`" for t in sorted(texts)) or name.split(".")[0])
        elif name in ("get_current_user", "get_signed_in_user"):
            found.add(SIGNED_IN)
        elif "worker" in name or "service_token" in name or "internal" in name:
            found.add(WORKER)
        elif "superuser" in name:
            found.add("superuser")
        found |= _needs(part)
    return found


def text() -> str:
    from app.main import app
    from fastapi.routing import APIRoute

    groups = {}
    for route in (r for r in app.routes if isinstance(r, APIRoute)):
        path = route.path.removeprefix(PREFIX) or "/"
        needs = _needs(route.dependant)
        if len(needs) > 1:
            needs.discard(SIGNED_IN)
        first = " ".join((route.description or route.name).split("\n\n")[0].split()).replace("|", "\\|")
        for method in sorted(route.methods):
            groups.setdefault(path.split("/")[1], []).append((path, method, ", ".join(sorted(needs)) or "–", first[:160]))
    lines = ["# All routes", "", "Made by `scripts/list_routes.py`. Do not edit it by hand. Paths start with `/api/v1`; `api.md` explains the main ones.",
             "\"–\" means that the route itself asks for no sign-in: it is public or checks the caller in its own code.", ""]
    for group in sorted(groups):
        lines += [f"## {group or 'root'}", "", "| Route | Needs | What it does |", "|---|---|---|"]
        lines += [f"| `{m} {p}` | {n} | {d} |" for p, m, n, d in sorted(groups[group])] + [""]
    return "\n".join(lines)


if __name__ == "__main__":
    (ROOT / "contract" / "routes.md").write_text(text())
