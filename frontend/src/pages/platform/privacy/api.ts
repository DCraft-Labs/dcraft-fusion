import { useQuery } from "@tanstack/react-query";
import type { StatusKind } from "@/lib/status";
import { get } from "../api";

/** What the module's screens say about it. */
export const PRIVACY_TEXT = {
  module: "privacy" as const,
  question: "Can I erase a person?",
  whenOn: "Erases a person from every copy of your tables, keeps them out afterwards and gives you a record of what was checked. Every erasure needs two people.",
  whenOff: "Nobody can request or approve an erasure, set a legal hold or compare a table with its source until it is on again.",
};

/** What an erasure does not reach. With known_copy_id it is an old copy that nothing writes any more. */
export interface NotCovered {
  table_ref: string;
  reason: string;
  known_copy_id?: string;
}

export const tablesIn = (missed: NotCovered[]) => new Set(missed.map((m) => m.table_ref)).size;

export interface Readiness {
  tables: number;
  with_person_key: number;
  without_person_key: string[];
  unchecked_columns: number;
  ready: boolean;
  not_covered: NotCovered[];
  person_hash_key_set: boolean;
  /** Kinds of destination that hold each table. An erasure goes to all of them. */
  stored_in: Record<string, string[]>;
  /** Active connections whose writer does not check the do-not-load list. */
  unguarded_connections: string[];
}

export type ErasureStatus =
  | "requested" | "approved" | "blocked_by_hold" | "running" | "verifying" | "completed" | "failed" | "rejected";

export interface Erasure {
  erasure_request_id: string;
  status: ErasureStatus;
  deadline: string;
  requested_by: string;
  approved_by: string | null;
  created_at: string;
  closed_at: string | null;
  reason: string | null;
  failed_because: string | null;
  waiting_for_connections: string[];
  waiting_because?: string | null;
  /** What was done with messages the lake writer had set aside. */
  dead_letters?: { rows: number; reload: string[] } | null;
  tables: { table_ref: string; destination_id: string | null; engine: string; destination: string | null; rows: number | null; status: string; verified_at: string | null; error: string | null }[];
  not_covered: NotCovered[];
  law: string | null;
  origin: "console" | "file" | "intake";
  reference: string | null;
  /** Why the system that sent the request could not be told its status. */
  answer_error: string | null;
  left_out: string[];
  places: number;
  places_open: number;
}

export interface Hold {
  legal_hold_id: string;
  reason: string;
  table_ref: string | null;
  one_person: boolean;
  starts_at: string;
  ends_at: string | null;
  active: boolean;
  requested_by: string;
  release_requested_by: string | null;
  released_by: string | null;
  released_at: string | null;
  erasures_already_running?: string[];
  /** Erasures that left tables out because of this hold. */
  left_out_of?: string[];
}

export interface KeptOut {
  suppressed_person_id: string;
  table_ref: string;
  connection_id: string;
  person_hash: string;
  since: string;
  erasure_request_id: string | null;
  /** Two people let somebody in again. This one asked. */
  release_requested_by: string | null;
  /** The table whose name this one took over, or whose source it shares. */
  carried_from: string | null;
  held_changes: number;
  last_held_at: string | null;
}

export const ERASURE_STATUS: Record<ErasureStatus, { kind: StatusKind; label: string }> = {
  requested: { kind: "lagging", label: "Waiting for approval" },
  approved: { kind: "initial", label: "Approved" },
  blocked_by_hold: { kind: "degraded", label: "Stopped by a legal hold" },
  running: { kind: "initial", label: "Erasing" },
  verifying: { kind: "initial", label: "Checking" },
  completed: { kind: "healthy", label: "Erased" },
  failed: { kind: "failed", label: "Failed" },
  rejected: { kind: "paused", label: "Rejected" },
};

export const isClosed = (e: Erasure) => e.closed_at !== null;

export const useReadiness = () =>
  useQuery({ queryKey: ["platform", "privacy", "readiness"], queryFn: () => get<Readiness>("/privacy/readiness") });

export const useErasures = () =>
  useQuery({
    queryKey: ["platform", "privacy", "erasures"],
    queryFn: () => get<Erasure[]>("/privacy/erasures", { limit: 500 }),
    refetchInterval: 15_000,
  });

export const useErasure = (id: string) =>
  useQuery({
    queryKey: ["platform", "privacy", "erasures", id],
    queryFn: () => get<Erasure>(`/privacy/erasures/${id}`),
    refetchInterval: (q) => (q.state.data && isClosed(q.state.data) ? false : 5_000),
  });

export const useHolds = () =>
  useQuery({ queryKey: ["platform", "privacy", "holds"], queryFn: () => get<Hold[]>("/privacy/holds") });

export const useKeptOut = () =>
  useQuery({ queryKey: ["platform", "privacy", "suppressed"], queryFn: () => get<KeptOut[]>("/privacy/suppressed", { limit: 5000 }) });

