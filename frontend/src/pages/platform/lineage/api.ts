import { useQuery } from "@tanstack/react-query";
import { get } from "../api";

export interface Owner {
  user_id: string;
  name: string;
  active: boolean;
}
export interface TableLine {
  stream_id: string;
  connection_name: string;
  enabled: boolean;
  source: string;
  source_table: string;
  destination: string;
  table_ref: string;
  columns: number;
  not_sure: number;
  known: "sent" | "discovered" | "unknown";
  owner: Owner | null;
}
export interface Tables {
  recorded_since: string | null;
  tables: TableLine[];
}
export interface TargetColumn {
  name: string;
  type: string | null;
  from: { column: string; how: "same" | "changed" | "partial" | "hashed" }[];
  /** Numbers of the steps that touch it, from 1. */
  steps: number[];
  sure: boolean;
  why?: string;
  tags: string[];
}
export interface TableDetail {
  stream_id: string;
  connection_id: string;
  connection: { id: string; name: string };
  valid_from: string;
  enabled: boolean;
  source: { name: string; table: string; known: TableLine["known"] };
  destination: { name: string };
  steps: ({ type: string; column?: string } & Record<string, unknown>)[];
  targets: { table_ref: string; columns: TargetColumn[] }[];
  notes: string[];
  owners: Record<string, Owner>;
}
export interface Version {
  version_id: string;
  valid_from: string;
  valid_to: string | null;
  changes: string[];
}
/** A column of a source or of a destination, as the search gives it. */
export interface Found {
  namespace: string;
  dataset: string;
  table: string;
  system: string;
  column: string;
  type: string | null;
  tags: string[];
  stream_id: string | null;
  sure: boolean;
  why?: string;
}
export interface Edge {
  depth: number;
  from: Found;
  to: Found;
  how: string;
  sure: boolean;
  connection: string;
  steps: string[];
}
export interface Trace {
  column: Found;
  upstream: { edges: Edge[]; complete: boolean };
  downstream: { edges: Edge[]; complete: boolean };
}
export interface Untagged {
  table_ref: string;
  column: string;
  comes_from: string | string[];
  tags: string[];
  how: string;
}

export const HOW: Record<string, string> = {
  same: "as it is",
  changed: "changed",
  partial: "partly readable",
  hashed: "hashed",
};
export const KNOWN: Record<TableLine["known"], string> = {
  sent: "As sent",
  discovered: "From the source only",
  unknown: "Not known",
};

export const useTables = (at?: string) =>
  useQuery({
    queryKey: ["platform", "lineage", "tables", at ?? "now"],
    queryFn: () => get<Tables>("/lineage/tables", { at }),
    retry: false,
  });
