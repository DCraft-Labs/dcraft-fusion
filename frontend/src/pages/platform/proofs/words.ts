import { formatNumber } from "@/lib/utils";
import { count } from "../labels";
import type { CompareOptions, Result } from "./api";

export const KIND: Record<string, string> = {
  lake: "Lake", postgres: "PostgreSQL", clickhouse: "ClickHouse", snowflake: "Snowflake", bigquery: "BigQuery",
  redshift: "Amazon Redshift", motherduck: "MotherDuck", delta: "Delta Lake", fabric: "Microsoft Fabric",
  pgvector: "pgvector", qdrant: "Qdrant", opensearch: "OpenSearch", elasticsearch: "Elasticsearch", pinecone: "Pinecone",
};
export const kindName = (kind: string | null) => (kind ? KIND[kind] ?? kind : "");
export const VECTORS = ["pgvector", "qdrant", "opensearch", "elasticsearch", "pinecone"];

export function hours(n: number): string {
  if (n % 168 === 0) return n === 168 ? "week" : `${n / 168} weeks`;
  if (n % 24 === 0) return n === 24 ? "day" : `${n / 24} days`;
  return n === 1 ? "hour" : `${n} hours`;
}

export function what(o: CompareOptions): string {
  const parts = [o.recent ? `Rows of the last ${hours(o.recent.hours)} by ${o.recent.time_column}` : "All rows"];
  if (o.repair) parts.push("loads wrong rows again");
  if (o.other) parts.push(`beside ${o.other.name || `${o.other.schema}.${o.other.table}`}`);
  return parts.join(", ");
}

/** "2 missing, 1 different", or "" when nothing differs. */
export function differences(r: Partial<Pick<Result, "missing" | "extra" | "different" | "duplicates">>): string {
  return ([["missing", r.missing], ["too many", r.extra], ["different", r.different], ["there twice", r.duplicates]] as const)
    .filter(([, n]) => (n ?? 0) > 0)
    .map(([word, n]) => `${formatNumber(n)} ${word}`)
    .join(", ");
}

export const rows = (n: number) => count(n, "row");
