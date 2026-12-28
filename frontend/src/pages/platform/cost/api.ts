import { useQuery } from "@tanstack/react-query";
import { fetchAll } from "@/lib/api";
import { readsHistoryOnly } from "@/pages/connectors/components/connector-meta";
import { get } from "../api";
import type { ShortcutOptions } from "./shortcuts";

export interface CostSummary {
  spend_usd: number;
  waste_usd: number;
  queries: number;
  blocked: number;
  would_block: number;
  /** Of refused queries that could be estimated. */
  blocked_estimated_usd: number;
  /** Queries that were stopped while they ran. */
  stopped: number;
  by_day: { day: string; spend_usd: number; waste_usd: number }[];
  gateway: { queries: number; not_estimated: number; estimated_usd: number };
}

export interface WasteRow {
  fingerprint: string;
  sql_shape: string;
  engine: string;
  subject: string | null;
  runs: number;
  spend_usd: number;
  saving_usd: number;
  reasons: string[];
}

export interface Estimate {
  bytes: number | null;
  usd: number | null;
  confidence: "high" | "low";
  tables: string[] | null;
  reasons: string[] | null;
}

export type HistoryEngine = "snowflake" | "databricks" | "bigquery" | "redshift" | "redshift_serverless" | "trino";

export interface WarehouseLogin {
  destination_id: string;
  destination_name: string;
  connector_definition?: { connector_type?: HistoryEngine } | null;
}

/** The module's options that the console edits. Other keys of an engine are sent back as they were. */
export interface EngineOptions {
  usd_per_credit?: number;
  usd_per_dbu?: number;
  usd_per_tb?: number;
  usd_per_slot_hour?: number;
  usd_per_node_hour?: number;
  usd_per_million_input?: number;
  usd_per_million_cached?: number;
  usd_per_million_output?: number;
  usd_per_rpu_hour?: number;
  default_schema?: string;
  lake_catalogs?: string[];
}
export interface CostOptions {
  engines?: Record<string, EngineOptions>;
  storage_usd_per_tb_month?: number;
  shortcuts?: ShortcutOptions;
}

export const ENGINE_LABEL: Record<string, string> = {
  snowflake: "Snowflake",
  databricks: "Databricks",
  bigquery: "BigQuery",
  redshift: "Redshift",
  redshift_serverless: "Redshift Serverless",
  trino: "Trino",
  duckdb: "DuckDB",
  athena: "Athena",
  storage: "Storage",
};
export const MODEL = "model:";
export const engineLabel = (engine: string) => ENGINE_LABEL[engine] ?? (engine.startsWith(MODEL) ? `Model ${engine.slice(MODEL.length)}` : engine);

export const useCostSummary = (days: number) =>
  useQuery({ queryKey: ["platform", "cost", "summary", days], queryFn: () => get<CostSummary>("/cost/summary", { days }) });

export const useWaste = (days: number) =>
  useQuery({ queryKey: ["platform", "cost", "waste", days], queryFn: () => get<WasteRow[]>("/cost/waste", { days }) });

export const useWarehouseLogins = () =>
  useQuery({
    queryKey: ["destinations", "all"],
    queryFn: () => fetchAll<WarehouseLogin>("/destinations", "destinations"),
    select: (all) => all.filter(readsHistoryOnly),
  });
