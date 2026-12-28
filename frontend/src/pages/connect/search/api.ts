import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { get, isOpen } from "@/pages/platform/api";
import type { Connector } from "../api";
import type { Settings } from "../settings";

/** A job of the search service. */
export interface Run<R> {
  job_id: string;
  status: string;
  created_at: string;
  finished_at: string | null;
  result: Partial<R>;
  error: string | null;
}

export interface Collection {
  collection_id: string;
  name: string;
  description: string;
  destination_id: string;
  destination_name: string;
  connector_type: string;
  dest_schema: string;
  dest_table: string;
  enabled: boolean;
  log_questions: boolean;
  per_minute: number;
  /** Why nobody can search it now. */
  problem: string | null;
  changing: boolean;
  questions_7d: number;
  held_back_7d: number;
}

export interface StoreTable {
  destination_id: string;
  destination_name: string;
  connector_type: string;
  dest_schema: string;
  dest_table: string;
  connections: { id: string; name: string; status: string }[];
  /** Holds rights or people, not documents. */
  helper: boolean;
  collection_id: string | null;
}

export interface Asked {
  search_query_id: number;
  collection_id: string;
  collection_name: string;
  asked_at: string;
  who: string;
  on_behalf_of: string | null;
  outcome: "answered" | "refused" | "failed";
  hits: number;
  held_back: number;
  hidden_values: number;
  words: boolean;
  ms: number;
  question: string | null;
}

export interface Tried {
  documents: string[];
  held_back: number;
  words_searched: boolean;
  note: string;
  model: string;
}

export interface Question {
  question_id: string;
  question: string;
  documents: string[];
  email: string | null;
  groups: string[];
}

export interface Quality {
  model: string;
  questions: number;
  /** Questions with an expected document among the first ten. */
  found: number;
  expected_documents: number;
  found_documents: number;
  mean_reciprocal_rank: number;
  each: { question_id: string; rank: number; found: number; expected: number; note?: string }[];
}

export interface Counts {
  model: string;
  documents: number;
  pieces: number;
  unfinished: number;
  nobody: number;
  replaced: Record<string, number>;
}

export interface Counted {
  now: Counts;
  next: Counts;
  difference: { missing: number; extra: number; rights: number; ids: string[] };
}

export interface Reloaded {
  id: string;
  name: string;
  by_hand: boolean;
}

export interface ModelChange {
  change_id: string;
  old_model: string;
  new_model: string;
  created_at: string;
  reloaded_at: string | null;
  switched_at: string | null;
  ended_at: string | null;
  /** When the second copy is complete and answers the test questions as well. */
  switch_itself: boolean;
  connections: Reloaded[];
}

export interface StoreModel {
  destination_id: string;
  destination_name: string;
  connector_type: string;
  current: Settings;
  change: ModelChange | null;
  /** What speaks against switching now. */
  against: string[];
  reload: Run<unknown> | null;
  would_reload: Reloaded[];
  tables: { dest_schema: string; dest_table: string; last: Run<Counted> | null }[];
  measured: { collection_id: string; name: string; last: Run<{ now?: Quality; next?: Quality }> | null }[];
  past: ModelChange[];
}

export interface Mapping {
  schema: string;
  collection: string;
  id_field: string;
  text_fields: string[];
  rights_fields: string[];
  document_field: string;
}

interface Found {
  count: number;
  ids: string[];
}

export interface Leaks {
  total: number;
  looked: number;
  random: boolean;
  personal: Found;
  kinds: Record<string, number>;
  no_text: number;
  rights_checked: boolean;
  no_rights: Found;
  compared: number;
  no_source: number;
  gone: Found;
  rights_compared: number;
  same_names: boolean;
  wider: Found;
}

export interface OutsideStore {
  store_id: string;
  name: string;
  connector_type: string;
  settings: Settings;
  mapping: Mapping;
  most: number;
  compare_id: string | null;
  last: Run<Leaks> | null;
}

export interface HeldDocument {
  connection_id: string;
  connection_name: string;
  destination_id: string;
  destination_name: string;
  letter: string;
  table_ref: string;
  at: string;
  why: string;
  let_through: boolean;
}

interface HeldList {
  checked: string[];
  unchecked: string[];
  documents: HeldDocument[];
}

interface HeldText {
  document: string;
  passages: { text: string; rules: string[]; held: boolean }[];
}

const KINDS: Record<string, string> = {
  email: "e-mail addresses", phone: "phone numbers", card: "card numbers", iban: "bank accounts (IBAN)", aadhaar: "Aadhaar numbers", pan: "PAN numbers",
  ssn: "US social security numbers", nino: "UK insurance numbers", passport: "passport numbers", birth_date: "dates of birth",
};

/** "email" and a number, in words. */
export const kindsInWords = (kinds: Record<string, number> | null | undefined) =>
  Object.entries(kinds ?? {}).map(([kind, n]) => `${KINDS[kind] ?? kind.replace(/_/g, " ")}: ${formatNumber(n)}`).join(", ");

const key = (...parts: string[]) => ["ai-search", ...parts];
const while_ = (open: boolean | undefined) => (open ? 3_000 : false);

export const useCollections = () => useQuery({ queryKey: key("collections"), queryFn: () => get<Collection[]>("/search/collections") });
export const useStoreTables = () => useQuery({ queryKey: key("tables"), queryFn: () => get<StoreTable[]>("/search/tables") });

export const useQuestions = (id: string) =>
  useQuery({ queryKey: key("questions", id), queryFn: () => get<Question[]>(`/search/collections/${id}/questions`) });

export const useQuality = (id: string) =>
  useQuery({
    queryKey: key("quality", id),
    queryFn: () => get<Run<{ now: Quality; next: Quality }>[]>(`/search/collections/${id}/quality`),
    refetchInterval: (q) => while_(q.state.data?.some(isOpen)),
  });

export const useCounts = (id: string) =>
  useQuery({
    queryKey: key("counts", id),
    queryFn: () => get<Run<Counted>[]>(`/search/collections/${id}/counts`),
    refetchInterval: (q) => while_(q.state.data?.some(isOpen)),
  });

export const useModels = () => useQuery({ queryKey: key("models"), queryFn: () => get<StoreModel[]>("/search/models") });

export const useModel = (id: string) =>
  useQuery({
    queryKey: key("models", id),
    queryFn: () => get<StoreModel>(`/search/models/${id}`),
    refetchInterval: (q) => (q.state.data?.change ? 5_000 : false),
  });

export const useOutsideTypes = () =>
  useQuery({ queryKey: key("outside-types"), queryFn: () => get<Connector[]>("/search/outside/types"), staleTime: 5 * 60_000 });

export const useOutsideStores = () =>
  useQuery({
    queryKey: key("outside"),
    queryFn: () => get<OutsideStore[]>("/search/outside"),
    refetchInterval: (q) => while_(q.state.data?.some((s) => s.last && isOpen(s.last))),
  });

export const useHeld = () => useQuery({ queryKey: key("held"), queryFn: () => get<HeldList>("/search/held"), refetchInterval: 30_000 });

/** It quotes the document, so it is not kept after the dialog is closed. */
export const useHeldText = (h: HeldDocument) =>
  useQuery({ queryKey: ["ai-search-held-text", h.connection_id, h.letter], queryFn: () => get<HeldText>(`/search/held/${h.connection_id}/${h.letter}`), gcTime: 0, staleTime: Infinity, retry: false });

/** One change on the server. All screens of the search are read again afterwards. */
export function useSend<V>(send: (value: V) => Promise<unknown>, done: string | undefined, failed: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: send,
    onSuccess: () => {
      if (done) notify.success(done);
      return queryClient.invalidateQueries({ queryKey: ["ai-search"] });
    },
    onError: (err) => notify.error(failed, { description: formatApiDetail(err) }),
  });
}

export const post = (url: string, body?: unknown) => api.post(url, body);

export const lines = (text: string) => text.split(/[\n,]/).map((v) => v.trim()).filter(Boolean);

export const FORMS: Record<string, string> = { "": "As they are written", german: "German", english: "English", "german and english": "German and English" };
