"""One row in every table for one customer, and calls that fit every route.

New tables and new routes are picked up by themselves. A route whose body cannot be made up from its
model needs an entry in ``BODIES``; the test says so.
"""
from datetime import date, datetime, timedelta, timezone
from typing import Any, Dict, Optional
from uuid import UUID, uuid4

from sqlalchemy import MetaData, text
from sqlalchemy.dialects.postgresql import ARRAY, JSONB, UUID as PG_UUID
from sqlalchemy.types import JSON, Boolean, Date, DateTime, Integer, LargeBinary, Numeric, String, Time

from app.models.base import BaseModel

CANARY = "canary"
TABLE_REF = "canary_ns.canary_table"

# Columns that hold the ID of a row of another table without a foreign key that says so.
REFERS = {
    "source_id": "sources", "destination_id": "destinations", "connection_id": "connections", "stream_id": "streams",
    "collection_id": "search_collections", "compare_id": "search_collections", "contract_id": "data_contracts", "job_id": "platform_jobs",
    "agent_id": "agents", "owner_user_id": "users", "user_id": "users", "created_by": "users", "erasure_request_id": "erasure_requests",
    "alert_id": "alerts", "channel_id": "notification_channels", "rule_id": "alert_rules",
}
# Values that a CHECK or the code asks for.
VALUES = {
    ("policies", "mode"): "enforce", ("policies", "module"): "cost", ("cost_logins", "guard_mode"): "off", ("cost_stops", "state"): "over",
    ("proof_schedules", "every_hours"): 24, ("transform_checks", "status"): "needs_person", ("table_rules", "upkeep"): {},
    ("connections", "status"): "active", ("sources", "status"): "active", ("destinations", "status"): "active",
    ("erase_again_runs", "approved_by"): None, ("erasure_requests", "approved_by"): None, ("legal_holds", "released_by"): None,
    ("legal_holds", "release_requested_by"): None, ("token_readers", "created_by"): UUID(int=1),
}
# Shared by all customers on purpose. A canary in one of these would be shown rightly.
COMMON = {"alembic_version", "connector_definitions", "connector_versions", "permissions", "roles", "role_permissions", "installation_keys",
          "feature_flags", "maintenance_windows", "evidence", "evidence_heads", "module_settings", "spatial_ref_sys"}


class Everything:
    """Rows of one owner in every table: ``ids[table]`` is the primary key of the row."""

    def __init__(self, db, owner: Optional[UUID], connector_ids: Dict[str, UUID]):
        self.db, self.owner, self.ids = db, owner, {}
        self.mark = f"{CANARY}-{uuid4().hex[:8]}"
        self.tables = MetaData()
        self.tables.reflect(bind=db.connection(), only=lambda name, _: name in BaseModel.metadata.tables)
        self.connector_ids = connector_ids
        db.execute(text("SET LOCAL session_replication_role = replica"))  # tables that refer to each other
        names = [t for t in self.tables.tables if t not in COMMON]
        keys = {name: self._key(self.tables.tables[name]) for name in names}
        self.ids = {name: uuid4() for name in names if keys[name] is not None}
        for name in names:
            self._fill(self.tables.tables[name], keys[name])
        db.execute(text("SET LOCAL session_replication_role = origin"))
        db.commit()

    @staticmethod
    def _key(table):
        keys = list(table.primary_key.columns)
        return keys[0] if len(keys) == 1 and isinstance(keys[0].type, PG_UUID) else None

    def _fill(self, table, key) -> None:
        row = {}
        for column in table.columns:
            value = self._value(table, column, key)
            if value is not None:
                row[column.name] = value
        self.db.execute(table.insert().values(**row))
        if key is not None:
            self.ids[table.name] = row[key.name]

    def _value(self, table, column, key):
        if (table.name, column.name) in VALUES:
            return VALUES[(table.name, column.name)]
        if column.name == "bank_id":
            return self.owner or (self.ids[table.name] if column is key else None)
        if column.name == "sub_tenant_id":
            return None
        if isinstance(column.type, PG_UUID):
            if column.name == "connector_definition_id":
                return self.connector_ids[table.name]
            own = next(iter(column.foreign_keys)).column.table.name if column.foreign_keys else REFERS.get(column.name)
            if own in self.ids and own != table.name:
                return self.ids[own]
            if column is key:
                return self.ids[table.name]
            return None if column.nullable or column.server_default is not None else uuid4()
        if column.name == "table_ref":
            return TABLE_REF
        if isinstance(column.type, String) and column.server_default is None:
            return f"{self.mark} {column.name}"[:column.type.length]
        if column.nullable or column.server_default is not None or column.identity is not None:
            return None
        return self._required(column.type)

    @staticmethod
    def _required(kind):
        now = datetime.now(timezone.utc)
        for types, value in (((ARRAY,), []), ((JSONB, JSON), {}), ((Boolean,), True), ((Integer, Numeric), 1), ((DateTime,), now), ((Date,), now.date()),
                             ((Time,), now.time()), ((LargeBinary,), b"x")):
            if isinstance(kind, types):
                return value
        raise AssertionError(f"everything.py cannot make up a value of the type {kind!r}")

    def state(self) -> Dict[str, set]:
        """Every row as it stands, to see afterwards that none was changed or removed."""
        found = {name: set() for name in self.tables.tables if name not in COMMON}
        for name, line in self.db.execute(text(" UNION ALL ".join(f"SELECT '{name}', t::text FROM \"{name}\" t" for name in found))):
            found[name].add(line)
        self.db.commit()  # an open savepoint of this session would take the changes of the next call with it
        return found

    def owns(self, line: str) -> bool:
        """Whether a row is one of this owner's, or names one."""
        return self.mark in line or any(str(key) in line for key in self.ids.values())


# ---------------------------------------------------------------------------
# Calls
# ---------------------------------------------------------------------------

# Path and query names to the table whose row they name.
NAMES = {
    "source_id": "sources", "destination_id": "destinations", "connection_id": "connections", "stream_id": "streams", "channel_id": "notification_channels",
    "escalation_id": "alert_escalations", "rule_id": "alert_rules", "suppression_id": "alert_suppressions", "alert_id": "alerts",
    "change_id": "schema_change_events", "policy_id": "policies", "agent_id": "agents", "job_id": "platform_jobs", "hold_id": "legal_holds",
    "request_id": "erasure_requests", "suppressed_id": "suppressed_people", "place_id": "privacy_places", "confirmation_id": "privacy_confirmations",
    "run_id": "erase_again_runs", "intake_id": "privacy_intakes", "schedule_id": "proof_schedules", "team_id": "cost_teams",
    "finding_id": "findings", "collection_id": "search_collections", "question_id": "search_questions", "store_id": "search_outside_stores",
    "contract_id": "data_contracts", "check_id": "transform_checks", "user_id": "users", "owner_user_id": "users", "compare_id": "search_collections",
    "id": "sources", "notification_channel_id": "notification_channels",
}
# Where the same name means another table.
SPECIAL = {("run_id", "/api/v1/proofs/runs/{run_id}"): "proof_runs",
           ("hold_id", "/api/v1/capture/connections/{connection_id}/holds/{hold_id}"): "capture_holds"}
PLAIN = {"letter": "1700000000000-0", 
    "table_ref": TABLE_REF, "module": "cost", "action": "disable", "pod_name": "pod", "task_id": "1", "month": "2026-01", "q": CANARY, "format": "csv",
    "connector_type": "postgres", "pack_id": "eu", "schema_name": "canary_ns", "table_name": "canary_table", "namespace": "n", "dataset": "d", "column": "c",
    "email": "somebody@example.com", "url": "https://hooks.example.com/x", "engine": "snowflake",
}


class Caller:
    """Makes up the path, the query and the body of a call from the description of the API."""

    def __init__(self, document: Dict[str, Any], ids: Dict[str, UUID], bodies: Dict[str, Any]):
        self.document, self.ids, self.bodies = document, ids, bodies

    def call(self, client, method: str, path: str, headers):
        operation = self.document["paths"][path][method.lower()]
        url, query = path, {}
        for wanted in operation.get("parameters", ()):
            name = wanted["name"]
            if wanted["in"] == "path":
                url = url.replace("{" + name + "}", str(self.value(name, wanted["schema"], path)))
            elif wanted["in"] == "query" and (wanted["required"] or name in NAMES):
                query[name] = self.value(name, wanted["schema"], path)
        body = self.body(operation, f"{method} {path}")
        return client.request(method, url, params=query, headers=headers, **({} if body is None else {"json": body}))

    def body(self, operation, route: str):
        content = operation.get("requestBody", {}).get("content", {}).get("application/json")
        if content is None:
            return None
        made = self.value("", content["schema"], route)
        given = self.bodies.get(route, {})
        return {**made, **given} if isinstance(made, dict) else given or made

    def value(self, name: str, schema: Dict[str, Any], where: str):
        if "$ref" in schema:
            return self.value(name, self.document["components"]["schemas"][schema["$ref"].rsplit("/", 1)[1]], where)
        for several in ("anyOf", "oneOf", "allOf"):
            if several in schema:
                return self.value(name, next(s for s in schema[several] if s.get("type") != "null"), where)
        if name in NAMES and schema.get("format") == "uuid":
            return str(self.ids[SPECIAL.get((name, where), NAMES[name])])
        if "const" in schema:
            return schema["const"]
        if "enum" in schema:
            return PLAIN[name] if PLAIN.get(name) in schema["enum"] else schema["enum"][0]
        kind = schema.get("type")
        if kind == "object" or "properties" in schema:
            wanted = set(schema.get("required", ())) | {key for key in schema.get("properties", ()) if key.removesuffix("s") in NAMES}
            return {key: self.value(key, schema["properties"][key], where) for key in sorted(wanted)}
        if kind == "array":
            return [self.value(name.removesuffix("s"), schema.get("items", {}), where) for _ in range(max(1, schema.get("minItems", 1)))]
        if kind in ("integer", "number"):
            return max(1, schema.get("minimum", 1))
        if kind == "boolean":
            return True
        if schema.get("format") == "uuid":
            return str(uuid4())
        if schema.get("format") == "date-time":
            return (datetime.now(timezone.utc) + timedelta(days=1)).isoformat()
        if schema.get("format") == "date":
            return date.today().isoformat()
        return PLAIN.get(name, "something")
