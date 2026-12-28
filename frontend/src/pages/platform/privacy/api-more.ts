import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { get } from "../api";

export interface Law {
  law: string;
  name: string;
  months: number | null;
  days: number | null;
  note: string;
  changed: boolean;
}
export interface Laws {
  laws: Law[];
  default_law: string;
  warn_days: number;
  statement: string;
}
export interface Place {
  privacy_place_id: string;
  name: string;
  kind: string;
  how: string | null;
  responsible_id: string;
  responsible: string | null;
  way: Way;
  state: "checking" | "working" | "failed" | null;
  reason: string | null;
  /** What the check of the login has to say. */
  found: string[];
}
export interface Confirmation {
  privacy_confirmation_id: string;
  erasure_request_id: string;
  name: string;
  kind: string;
  how: string | null;
  deadline: string;
  responsible: string | null;
  mine: boolean;
  outcome: string | null;
  note: string | null;
  confirmed_by: string | null;
  confirmed_at: string | null;
  way: Way;
  state: string;
  error: string | null;
  due_at: string | null;
  parts: Part[];
  /** False: the parts are what was found, and nothing has been deleted yet. */
  erased: boolean;
  notes: string[];
  looked_at: string | null;
  proof: { text: string; sha256: string } | null;
  checked: boolean;
  approved_by: string | null;
}
export const APP_WAYS = ["hubspot", "stripe", "salesforce", "atlassian"] as const;
export type AppWay = (typeof APP_WAYS)[number];
export const isApp = (way: string): way is AppWay => (APP_WAYS as readonly string[]).includes(way);
export type Way = "ask" | "database" | "task" | "kafka" | "redis" | "feast" | "webhook" | AppWay;
/** What is, or was, in one table, topic or key of a place outside. */
export interface Part {
  name: string;
  rows: number;
  how?: string;
  effect: string;
  until?: string;
  stuck?: string;
}
export interface Intake {
  privacy_intake_id: string;
  name: string;
  law: string | null;
  callback_url: string | null;
  callback_error: string | null;
  created_at: string;
  last_used_at: string | null;
  revoked_at: string | null;
}
export interface AgainRun {
  erase_again_run_id: string;
  reason: string;
  connection_id: string | null;
  table_ref: string | null;
  status: string;
  requested_by: string;
  created_at: string;
  failed_because: string | null;
  waiting_for_connections: string[];
  tables: { table_ref: string; engine: string; people: number; protected: number; rows: number; status: string; error: string | null }[];
  not_covered: { table_ref: string; reason: string }[];
}
export interface LedgerCopySettings {
  bucket: string;
  prefix: string;
  region: string | null;
  endpoint: string | null;
  access_key: string | null;
  has_secret: boolean;
  lock_days: number;
  every_minutes: number;
  enabled: boolean;
  written_seq: number;
  written_at: string | null;
  error: string | null;
}

export const PLACE_KIND: Record<string, string> = {
  backup: "Backup",
  topic: "Kafka topic",
  cache: "Cache",
  source: "Source database",
  feature_store: "Feature store",
  export: "Export or file share",
  other: "Other",
};
export const WAY: Record<Way, string> = {
  ask: "Ask the person responsible",
  database: "Delete the rows in a source database",
  task: "Signed task for the owner of a source",
  kafka: "Kafka topics",
  redis: "Redis",
  feast: "Feast, with its online store in Redis",
  webhook: "Webhook to another system",
  hubspot: "Erase in HubSpot",
  stripe: "Erase in Stripe",
  salesforce: "Erase in Salesforce",
  atlassian: "Delete the Atlassian account",
};
export const EFFECT: Record<string, string> = {
  delete: "deleted",
  cascade: "deleted with them by a foreign key",
  clear: "kept, with an empty link to the person",
  tombstone: "marked for deletion, gone when Kafka cleans up",
  expires: "gone by itself",
  none: "",
};
export const WILL: Record<string, string> = {
  delete: "will be deleted",
  cascade: "will be deleted with them by a foreign key",
  clear: "will be kept, and the link to the person emptied",
  tombstone: "will get a tombstone, and is gone when Kafka cleans up",
};
export const OUTCOME: Record<string, string> = {
  removed: "The person was removed",
  expires: "The data goes away by itself on a fixed day",
  not_there: "The person was not there",
};
export const ENGINE: Record<string, string> = {
  iceberg: "Iceberg",
  postgres: "PostgreSQL",
  clickhouse: "ClickHouse",
  snowflake: "Snowflake",
  bigquery: "BigQuery",
  redshift: "Amazon Redshift",
  motherduck: "MotherDuck",
  delta: "Delta Lake",
  fabric: "Microsoft Fabric",
  pgvector: "pgvector",
  qdrant: "Qdrant",
  opensearch: "OpenSearch",
  elasticsearch: "Elasticsearch",
  pinecone: "Pinecone",
};

export const lawTime = (l: Law) => (l.months ? `${l.months} month${l.months === 1 ? "" : "s"}` : `${l.days} days`);

const key = (...rest: unknown[]) => ["platform", "privacy", ...rest];

export const useLaws = () => useQuery({ queryKey: key("laws"), queryFn: () => get<Laws>("/privacy/laws") });
export const usePlaces = () => useQuery({ queryKey: key("places"), queryFn: () => get<Place[]>("/privacy/places"), refetchInterval: (q) => (q.state.data?.some((p) => p.state === "checking") ? 5_000 : false) });
export const useResponsible = () =>
  useQuery({ queryKey: key("responsible"), queryFn: () => get<{ user_id: string; name: string }[]>("/privacy/people-responsible") });
export const useConfirmations = (requestId?: string) =>
  useQuery({
    queryKey: key("confirmations", requestId ?? "open"),
    queryFn: () => get<Confirmation[]>("/privacy/confirmations", requestId ? { erasure_request_id: requestId } : { only_open: true }),
    refetchInterval: (q) => (q.state.data?.some((c) => c.way !== "ask" && !c.confirmed_at) ? 15_000 : false),
  });
export const useIntakes = () => useQuery({ queryKey: key("intakes"), queryFn: () => get<Intake[]>("/privacy/intakes") });
export const useRuns = () =>
  useQuery({
    queryKey: key("again"),
    queryFn: () => get<AgainRun[]>("/privacy/erase-again"),
    refetchInterval: (q) => (q.state.data?.some((r) => ["approved", "running", "verifying"].includes(r.status)) ? 5_000 : false),
  });
export const useLedgerCopy = (enabled: boolean) =>
  useQuery({ queryKey: key("ledger-copy"), queryFn: () => get<LedgerCopySettings | null>("/privacy/ledger-copy"), enabled });

/** Posts, refreshes every privacy screen and says what happened. */
export function useSend<T = unknown>(done: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ path, body, method = "post" }: { path: string; body?: unknown; method?: "post" | "put" | "delete" }) =>
      (method === "delete" ? api.delete<T>(path) : api[method]<T>(path, body)).then((r) => r.data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      if (done) notify.success(done);
    },
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });
}
