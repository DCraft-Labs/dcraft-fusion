import type { KeyValueItem } from "@/components/ui/key-value";
import type { StatusKind } from "@/lib/status";
import { statusKind } from "@/lib/status";

export type Reachability = "reachable" | "unreachable" | "untested";

/** Normalise the backend's connection_test_status ("success" | "failure" | "failed" | null). */
export function reachability(testStatus?: string | null): Reachability {
  const s = (testStatus ?? "").toLowerCase();
  if (s === "success") return "reachable";
  if (s === "failure" || s === "failed" || s === "error") return "unreachable";
  return "untested";
}

export const REACHABILITY_LABEL: Record<Reachability, string> = {
  reachable: "Reachable",
  unreachable: "Unreachable",
  untested: "Not tested",
};

export const REACHABILITY_KIND: Record<Reachability, StatusKind> = {
  reachable: "healthy",
  unreachable: "failed",
  untested: "neutral",
};

/** Status chip kind + label for a source/destination lifecycle status (active, draft, inactive, error). */
export function resourceStatus(raw?: string | null): { kind: StatusKind; label: string } {
  const value = (raw ?? "").toLowerCase();
  const label =
    value === "active"
      ? "Active"
      : value === "draft"
        ? "Draft"
        : value === "inactive"
          ? "Inactive"
          : value === "error"
            ? "Error"
            : value
              ? value.charAt(0).toUpperCase() + value.slice(1)
              : "Unknown";
  return { kind: statusKind(raw), label };
}

export const DB_DEFAULT_PORT: Record<string, string> = {
  postgres: "5432",
  postgresql: "5432",
  "postgres-wal": "5432",
  mysql: "3306",
  "mysql-binlog": "3306",
  mariadb: "3306",
  mongodb: "27017",
  mongo: "27017",
};

/** MariaDB is read the same way as MySQL and needs the same settings. */
export const isMysqlType = (t?: string | null) => t === "mysql" || t === "mariadb";

export const isPostgresType = (t?: string | null) => t === "postgres" || t === "postgresql" || t === "postgres-wal";

interface Connection {
  connection_id: string;
  connection_name: string;
  status?: string;
  source_id?: string;
  destination_id?: string;
  source?: { source_id?: string; source_name?: string; connector_type?: string };
  destination?: { destination_id?: string; destination_name?: string; connector_type?: string };
  created_at?: string;
}

export function connectionsForSource(all: Connection[], sourceId?: string): Connection[] {
  return all.filter((c) => c.source_id === sourceId || c.source?.source_id === sourceId);
}

export function connectionsForDestination(all: Connection[], destinationId?: string): Connection[] {
  return all.filter((c) => c.destination_id === destinationId || c.destination?.destination_id === destinationId);
}

export type { Connection as ConnectionRow };

const SECRET_KEY = /(password|secret|token|private_key|passphrase|access_key|credential)/i;

const humanize = (key: string) => {
  const s = key.replace(/[_-]+/g, " ").trim();
  return s.charAt(0).toUpperCase() + s.slice(1);
};

/**
 * Turn a config object into KeyValue items: skips empty values, masks anything that
 * looks like a secret, stringifies nested values. `omit` drops keys shown elsewhere.
 */
export function configItems(config: Record<string, unknown> | null | undefined, omit: string[] = []): KeyValueItem[] {
  return Object.entries(config ?? {})
    .filter(([k, v]) => !omit.includes(k) && v !== null && v !== undefined && v !== "")
    .map(([k, v]) => {
      if (SECRET_KEY.test(k)) return { label: humanize(k), value: "••••••••", mono: true };
      if (typeof v === "boolean") return { label: humanize(k), value: v ? "Yes" : "No" };
      if (typeof v === "object") return { label: humanize(k), value: JSON.stringify(v), mono: true, span: 2 as const };
      return { label: humanize(k), value: String(v), mono: true };
    });
}

/** Logins kept only to read query history for the cost module. Nothing is copied into them. A login with `connect` settings is a real destination. */
const QUERY_HISTORY_TYPES = ["snowflake", "databricks", "trino", "bigquery", "redshift", "redshift_serverless"];

export const readsHistoryOnly = (d: {
  connector_definition?: { connector_type?: string } | null;
  connection_config?: Record<string, unknown> | null;
}) => QUERY_HISTORY_TYPES.includes(d.connector_definition?.connector_type ?? "") && !d.connection_config?.connect;
