/** Every screen of the console. Addresses with an id take the first record the server has. */
import { BASE, TOKEN } from "./chrome.mjs";

export async function get(path) {
  const response = await fetch(`${BASE}/api/v1${path}`, { headers: { Authorization: `Bearer ${TOKEN}` } });
  if (!response.ok) return null;
  return response.json();
}

/** Changes something on the server, for a test that needs a record of its own. */
export async function send(method, path, body) {
  const response = await fetch(`${BASE}/api/v1${path}`, {
    method,
    headers: { Authorization: `Bearer ${TOKEN}`, "Content-Type": "application/json" },
    body: body && JSON.stringify(body),
  });
  if (!response.ok) throw new Error(`${method} ${path}: ${response.status} ${await response.text()}`);
  return response.status === 204 ? null : response.json();
}

/** The records of a list answer, whatever the list is called in it. */
const rows = (body) => (Array.isArray(body) ? body : Object.values(body ?? {}).find(Array.isArray) ?? []);

const first = (path, key, to, pick = () => true) => {
  const find = async () => {
    const row = rows(await get(path)).find(pick);
    return row ? to(encodeURIComponent(row[key])) : null;
  };
  find.screen = to(":id");
  return find;
};

export const SCREENS = [
  "/dashboard",
  "/connections",
  "/connections/new",
  first("/connections", "connection_id", (id) => `/connections/${id}`),
  first("/connections", "connection_id", (id) => `/connections/${id}/edit`),
  "/sources",
  "/sources/new",
  first("/sources", "source_id", (id) => `/sources/${id}`),
  first("/sources", "source_id", (id) => `/sources/${id}/edit`),
  "/destinations",
  "/destinations/new",
  first("/destinations", "destination_id", (id) => `/destinations/${id}`),
  first("/destinations", "destination_id", (id) => `/destinations/${id}/edit`),
  "/connectors",
  first("/connector-definitions", "connector_id", (id) => `/connectors/${id}`),
  "/monitoring",
  "/monitoring/workers",
  first("/connections", "connection_id", (id) => `/monitoring/connections/${id}`),
  "/dlq",
  first("/connections", "connection_id", (id) => `/dlq/${id}`),
  "/schema-evolution",
  first("/connections", "connection_id", (id) => `/schema-evolution/${id}`),
  "/alerts",
  first("/alerts", "alert_id", (id) => `/alerts/${id}`),
  "/alerts/rules",
  "/alerts/rules/new",
  first("/alerts/rules", "rule_id", (id) => `/alerts/rules/${id}`),
  "/alerts/channels",
  "/alerts/channels/new",
  first("/alerts/channels", "channel_id", (id) => `/alerts/channels/${id}`),
  "/alerts/escalation",
  "/alerts/suppressions",
  "/upkeep",
  first("/upkeep/tables", "table_ref", (ref) => `/upkeep/${ref}`),
  "/privacy",
  first("/privacy/erasures", "erasure_request_id", (id) => `/privacy/${id}`),
  "/comparisons",
  first("/proofs/runs", "run_id", (id) => `/comparisons/${id}`),
  "/cost",
  "/ai-access",
  "/ai-search",
  first("/search/models", "destination_id", (id) => `/ai-search/models/${id}`),
  first("/search/collections", "collection_id", (id) => `/ai-search/${id}`),
  "/residency",
  "/policies",
  "/policies/new",
  first("/platform/policies", "policy_id", (id) => `/policies/${id}`),
  first("/platform/policies", "policy_id", (id) => `/policies/${id}/edit`),
  "/column-tags",
  first("/lineage/tables", "table_ref", (ref) => `/column-tags/${ref}`),
  "/lineage",
  first("/lineage/tables", "stream_id", (id) => `/lineage/${id}`),
  "/contracts",
  first("/lineage/tables", "stream_id", (id) => `/contracts/${id}`),
  "/agents",
  "/evidence",
  "/resource-config",
  "/settings",
  "/settings/profile",
  "/settings/password",
  "/settings/people",
  "/settings/usage",
];

/** The screens as addresses; one without a record is named in `missing`. */
export async function addresses() {
  const found = [];
  const missing = [];
  for (const screen of SCREENS) {
    const path = typeof screen === "string" ? screen : await screen();
    if (path) found.push(path);
    else missing.push(screen.screen);
  }
  // One form for each type the server can connect.
  for (const type of (await get("/connect/types")) ?? []) found.push(`/${type.category}s/new/${type.connector_type}`);
  return { found, missing };
}

/** Addresses of records that are not there: each must say so in words, under a heading. */
const GONE = "00000000-0000-4000-8000-00000000dead";
export const UNKNOWN = [
  "connections", "connections/ID/edit", "sources", "sources/ID/edit", "destinations", "destinations/ID/edit", "connectors",
  "monitoring/connections", "dlq", "schema-evolution", "alerts", "alerts/rules", "alerts/channels", "upkeep", "privacy",
  "comparisons", "ai-search", "ai-search/models", "policies", "lineage", "contracts",
].map((screen) => `/${screen.includes("ID") ? screen.replace("ID", GONE) : `${screen}/${GONE}`}`);
