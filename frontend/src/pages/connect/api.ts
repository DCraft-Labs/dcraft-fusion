import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { KeyValueItem } from "@/components/ui/key-value";
import { configItems, isMysqlType, isPostgresType } from "@/pages/connectors/components/connector-meta";
import { HIDDEN, type Settings } from "./settings";

export type Category = "source" | "destination";
export type SystemGroup = "databases" | "streams" | "files" | "apps" | "warehouses" | "vectors";

export interface ConnectField {
  key: string;
  label: string;
  kind: "text" | "number" | "switch" | "choice" | "long_text" | "host_key";
  secret: boolean;
  /** Says which system is called. Changing it asks for the secrets again. */
  address: boolean;
  /** Says how the called system must prove who it is. Changing it asks for the secrets again as well. */
  guards: boolean;
  required: boolean;
  default: string | number | boolean | null;
  choices: string[];
  help: string;
  show_if: Record<string, unknown> | null;
}

/** One type of the connect service, as the server describes it. */
export interface Connector {
  connector_type: string;
  category: Category;
  name: string;
  group: SystemGroup;
  fields: ConnectField[];
  live_changes: boolean;
  erases_people: boolean;
  needs: string;
  /** Whether a person picks the column that new changes are found by. Not sent by every server version. */
  cursor?: "none" | "optional" | "required";
}

/** A saved source or destination, as the existing list and detail routes return it. */
export interface SystemRow {
  connector_definition_type?: string | null;
  connector_definition?: { connector_type?: string } | null;
  config?: Record<string, unknown> | null;
  connection_config?: Record<string, unknown> | null;
}

export const useConnectTypes = () =>
  useQuery({
    queryKey: ["connect", "types"],
    queryFn: () => api.get<Connector[]>("/connect/types").then((r) => r.data),
    staleTime: 5 * 60_000,
  });

export const findConnector = (all: Connector[] | undefined, category: Category, type?: string | null) =>
  all?.find((c) => c.category === category && c.connector_type === (type ?? "").toLowerCase());

export function useConnector(category: Category, type?: string | null) {
  return findConnector(useConnectTypes().data, category, type);
}

/** The settings of a system that the connect service handles, or null for every other system. */
export function settingsOf(row?: SystemRow | null): Settings | null {
  const found = row?.config?.connect ?? row?.connection_config?.connect;
  return found && typeof found === "object" ? (found as Settings) : null;
}

export const typeOf = (row?: SystemRow | null) =>
  row?.connector_definition_type ?? row?.connector_definition?.connector_type ?? "";

/** Where a system is, for lists: the values of its address fields. */
export function addressOf(row: SystemRow, connector?: Connector): string | null {
  const settings = settingsOf(row);
  if (!settings || !connector) return null;
  const parts = connector.fields
    .filter((f) => f.address && !f.secret && f.kind !== "switch")
    .map((f) => settings[f.key])
    .filter((v) => v !== undefined && v !== null && v !== "");
  return parts.length ? parts.join(" · ") : null;
}

export function settingItems(settings: Settings, connector?: Connector): KeyValueItem[] {
  if (!connector) return configItems(settings);
  return connector.fields
    .filter((f) => settings[f.key] !== undefined && settings[f.key] !== null)
    .map((f) => {
      const value = settings[f.key];
      if (f.secret) return { label: f.label, value: HIDDEN, mono: true };
      if (f.kind === "switch") return { label: f.label, value: value ? "On" : "Off" };
      return { label: f.label, value: String(value), mono: true, ...(f.address && { copy: String(value) }) };
    });
}

export interface CheckResult {
  ok: boolean;
  message: string;
}

/** Tests a saved system and stores the result with it. */
export async function checkSaved(category: Category, id: string): Promise<CheckResult> {
  if (category === "destination") return (await api.post<CheckResult>(`/connect/destinations/${id}/check`)).data;
  const { data } = await api.post(`/sources/${id}/test-connection`);
  return { ok: data.status === "success", message: data.message ?? "" };
}

/** Tests any saved destination. The connect service has its own route for the ones it writes to. */
export async function testDestination(id: string, row: SystemRow) {
  if (!settingsOf(row)) return (await api.post(`/destinations/${id}/test-connection`)).data;
  const { ok, message } = await checkSaved("destination", id);
  return { status: ok ? "success" : "failed", message };
}

/** Types with their own form in this console. All others come from the server's description. */
export function builtIn(category: Category, type: string): { group: SystemGroup } | null {
  if (isPostgresType(type)) return { group: "databases" };
  if (category === "source") return isMysqlType(type) || type === "mongodb" ? { group: "databases" } : null;
  return type === "iceberg" ? { group: "warehouses" } : null;
}

export const GROUPS: [SystemGroup, string][] = [
  ["databases", "Databases"],
  ["streams", "Streams"],
  ["files", "Files"],
  ["apps", "Apps"],
  ["warehouses", "Warehouses and lakes"],
  ["vectors", "Vector stores"],
];

/** What a person should know before choosing this type. */
export const abilityOf = (c: Connector) =>
  c.category === "source"
    ? c.live_changes
      ? "Sees changes and deletes"
      : "Does not see deletes live"
    : c.erases_people
      ? "Can erase a person"
      : "Cannot erase a person";

/** Where the sender of a webhook delivers. `old_path` also works, for a source from before every source had an address of its own. */
export const useWebhookAddress = (id: string) =>
  useQuery({
    queryKey: ["sources", id, "webhook-address"],
    queryFn: () => api.get<{ path: string; old_path: string | null }>(`/connect/sources/${id}/address`).then((r) => r.data),
  });
