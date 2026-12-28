import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { get } from "../api";
import type { Mode } from "../types";
import type { HistoryEngine } from "./api";

export interface Limits {
  max_minutes: number | null;
  max_bytes: number | null;
  max_usd: number | null;
  daily_usd_per_user: number | null;
  include_writes: boolean;
  exempt_users: string[];
}

export interface LoginSettings {
  import_every_minutes: number | null;
  guard_mode: Mode;
  guard_every_seconds: number;
  guard_limits: Limits;
}

export interface WatchedLogin extends LoginSettings {
  destination_id: string;
  name: string;
  engine: HistoryEngine;
  imported_at: string | null;
  import_failed_at: string | null;
  looked_at: string | null;
  look_error: string | null;
  notes: string[];
}

export interface Control {
  title: string;
  who: string;
  effect: string;
  command: string;
}

export interface Stages {
  before: { by: "us" | "warehouse"; what: string }[];
  during: Stages["before"];
  after: Stages["before"];
}

/** `on` is null when the login may not see it. */
export interface OwnLimit {
  title: string;
  on: boolean | null;
  detail: string;
}

export interface Stop {
  cost_stop_id: string;
  login: string | null;
  engine: string;
  external_id: string;
  subject: string | null;
  sql_shape: string | null;
  mode: Mode;
  state: "over" | "asked" | "stopped" | "not_stopped" | "ended";
  reason: string;
  error: string | null;
  found_at: string;
  running_ms: number;
  estimated_usd: number | null;
}

export interface IdleRow {
  login: string | null;
  engine: string;
  warehouse: string;
  size: string | null;
  exists: boolean;
  auto_stop_seconds: number | null;
  units: number;
  idle_units: number | null;
  idle_share: number | null;
  hours_not_known: number;
  idle_usd: number | null;
  saving_usd: number | null;
  advice: string | null;
  command: string | null;
}

export interface EngineRow {
  fingerprint: string;
  sql_shape: string;
  engine: string;
  suggested: string;
  runs: number;
  spend_usd: number | null;
  there_usd: number | null;
  saving_usd: number | null;
  basis: string[];
}

export interface Refusal {
  at: string;
  subject: string;
  policy_id: string;
  policy_name: string;
  reason: string | null;
}

export interface TeamInput {
  name: string;
  members: string[];
  daily_usd: number | null;
  monthly_usd: number | null;
  warn_percent: number;
  jump_factor: number | null;
}

export interface Team extends TeamInput {
  cost_team_id: string;
  today_usd: number;
  month_usd: number;
  usual_day_usd: number | null;
}

const key = (...rest: unknown[]) => ["platform", "cost", ...rest];

export const useLogins = () =>
  useQuery({ queryKey: key("logins"), queryFn: () => get<WatchedLogin[]>("/cost/logins"), refetchInterval: 15_000 });
export const useStops = (days: number) =>
  useQuery({ queryKey: key("stops", days), queryFn: () => get<Stop[]>("/cost/stops", { days }), refetchInterval: 15_000 });
export const useControls = (id: string) =>
  useQuery({ queryKey: key("controls", id), queryFn: () => get<{ documentation: string; controls: Control[]; stages: Stages; gateway: string }>(`/cost/logins/${id}/controls`) });
export const useOwnLimits = (id: string) =>
  useQuery({ queryKey: key("own-limits", id), queryFn: () => get<OwnLimit[]>(`/cost/logins/${id}/own-limits`), enabled: false, retry: false });
export const useIdle = (days: number) => useQuery({ queryKey: key("idle", days), queryFn: () => get<IdleRow[]>("/cost/idle", { days }) });
export const useEngines = (days: number) =>
  useQuery({ queryKey: key("engines", days), queryFn: () => get<EngineRow[]>("/cost/engines", { days }) });
export const useRefusals = () => useQuery({ queryKey: key("refusals"), queryFn: () => get<Refusal[]>("/cost/refusals", { days: 7 }) });
export const useTeams = () => useQuery({ queryKey: key("teams"), queryFn: () => get<Team[]>("/cost/teams") });

/** The server replaces every setting of a login, so the ones not changed here are sent back as they are. */
export function useSaveLogin() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ login, change }: { login: WatchedLogin; change: Partial<LoginSettings> }) => {
      const { import_every_minutes, guard_mode, guard_every_seconds, guard_limits } = login;
      return api.put<WatchedLogin>(`/cost/logins/${login.destination_id}`, { import_every_minutes, guard_mode, guard_every_seconds, guard_limits, ...change });
    },
    onSuccess: () => queryClient.invalidateQueries({ queryKey: key() }),
    onError: (err) => notify.error("Couldn't save the settings of the login", { description: formatApiDetail(err) }),
  });
}

export function useSaveTeam(id?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (team: TeamInput) => (id ? api.put(`/cost/teams/${id}`, team) : api.post("/cost/teams", team)),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: key("teams") }),
  });
}

export function useDeleteTeam() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => api.delete(`/cost/teams/${id}`),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: key("teams") }),
    onError: (err) => notify.error("Couldn't delete the team", { description: formatApiDetail(err) }),
  });
}

/** Text of an optional number field. `undefined` when it is not a number above 0. */
export function amount(text: string): number | null | undefined {
  if (!text.trim()) return null;
  const n = Number(text);
  return Number.isFinite(n) && n > 0 ? n : undefined;
}
