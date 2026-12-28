"""Fills "${NAME}" and "${file:path}" in the QueryFlux configuration.

Runs inside the container and writes to memory, so no secret reaches the disk or git.
Placeholders must stand inside double quotes: values are escaped for that.

A third file changes the first: each of its top-level blocks takes the place of the block with
the same name. So the guards and hooks are written down only once.
"""
import json
import os
import re
import sys
from pathlib import Path

PLACEHOLDER = re.compile(r"\$\{(file:)?([^}]+)\}")


def blocks(text: str) -> dict:
    """Top-level key -> its lines. What stands before the first key belongs to no block."""
    return {part.split(":", 1)[0]: part for part in re.split(r"(?m)^(?=[A-Za-z])", text) if re.match(r"[A-Za-z]\w*:", part)}


def users(text: str) -> str:
    """{"ana": "password"} as QueryFlux wants it. The group of its own is how policyd knows a user."""
    found = json.loads(text)
    if not found or any(not name or not isinstance(p, str) or len(p) < 16 for name, p in found.items()):
        sys.exit("SNOWFLAKE_USERS needs at least one user, and every password at least 16 characters")
    return json.dumps({name: {"password": p, "groups": [f"user:{name}"]} for name, p in found.items()})


REGION = re.compile(r"[a-z][a-z0-9-]{0,30}")


def with_regions(lines: list) -> list:
    """Adds an engine for each entry of SQL_REGIONS, "eu=https://trino.eu.example.com,in=...", as the group
    trino-<name>. An engine that asks for a login gets SQL_REGION_<NAME>_USER and SQL_REGION_<NAME>_PASSWORD."""
    clusters, groups = [], []
    for entry in filter(None, (e.strip() for e in os.environ.get("SQL_REGIONS", "").split(","))):
        name, _, address = (part.strip() for part in entry.partition("="))
        if not REGION.fullmatch(name) or not re.fullmatch(r"https?://[^\s\"'@/?#]+(:\d+)?/?", address) or f"  trino-{name}:" in clusters:
            sys.exit("SQL_REGIONS must be a list such as eu=https://trino.eu.example.com,in=https://trino.in.example.com")
        login = "SQL_REGION_" + name.upper().replace("-", "_")
        clusters += [f"  trino-{name}:", "    engine: trino", "    enabled: true", f'    endpoint: "{address.rstrip("/")}"',
                     "    queryAuth: {type: impersonate}"]
        if os.environ.get(login + "_PASSWORD"):
            if not address.startswith("https://"):
                sys.exit(f"SQL_REGIONS: {name} has a password, so its address must start with https://")
            clusters.append(f'    auth: {{type: basic, username: "${{{login}_USER}}", password: "${{{login}_PASSWORD}}"}}')
        groups.append(f"  trino-{name}: {{enabled: true, maxRunningQueries: 20, members: [trino-{name}]}}")
    if not clusters:
        return lines
    names = [group.split(":", 1)[0].strip() for group in groups]
    parts = {"clusters": clusters, "groups": groups, "router": ["  - type: pythonScript", '    script: "${file:guards/by_region.py}"'],
             # A Snowflake client chooses its engine once, when it signs in, so it names the region itself. policyd refuses a wrong one.
             "warehouses": ["  - type: header", "    headerName: snowflake.warehouse",
                            "    headerValueToGroup: {" + ", ".join(f"{n}: {n}, {n.upper()}: {n}" for n in names) + "}"]}
    out, used = [], set()
    for line in lines:
        marker = re.match(r"\s*# regions: (\w+)", line)
        out += parts[marker[1]] if marker else [line]
        used.update([marker[1]] if marker else [])
    if used not in ({"clusters", "groups", "router"}, {"clusters", "groups", "warehouses"}):
        sys.exit("config.yaml has lost its lines for SQL_REGIONS")
    return out


def main(template: str, target: str, changes: str = "") -> None:
    source = Path(template)
    missing = set()

    def fill(match: re.Match) -> str:
        if match[1]:
            value = (source.parent / match[2]).read_text(encoding="utf-8")
        else:
            name, _, usual = match[2].partition(":-")
            value = os.environ.get(name) or usual
            if not value:
                missing.add(name)
        return json.dumps(value)[1:-1]

    config = blocks(source.read_text(encoding="utf-8"))
    if changes:
        config.update(blocks(Path(changes).read_text(encoding="utf-8")))
    lines = with_regions("".join(config.values()).splitlines())
    text = "\n".join(line if line.lstrip().startswith("#") else PLACEHOLDER.sub(fill, line) for line in lines)
    if missing:
        sys.exit("not set: " + ", ".join(sorted(missing)))
    if changes:  # after the placeholders, so that a password is never read as one
        text = text.replace("SNOWFLAKE_USERS_HERE", users(os.environ.get("SNOWFLAKE_USERS") or "{}"))
    for name in ("QUERYFLUX_ADMIN_PASSWORD", "DUCKDB_PASSWORD", "POLICYD_TOKEN"):
        if len(os.environ[name]) < 16:
            sys.exit(f"{name} must have at least 16 characters")
    fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as out:
        out.write(text + "\n")


if __name__ == "__main__":
    main(*sys.argv[1:])
