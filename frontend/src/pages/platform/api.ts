import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { useAuthStore } from "@/stores/auth-store";
import type {
  Agent, ColumnTag, Job, LakeTable, ModuleName, ModuleSetting, Policy, PolicyModule, TableRule, UpkeepSettings,
} from "./types";

export const get = <T,>(url: string, params?: Record<string, unknown>) =>
  api.get<T>(url, { params }).then((r) => r.data);

/** False only when the signed-in user is known to lack it. The server decides in any case. */
export function useCan(permission: string): boolean {
  const user = useAuthStore((s) => s.user);
  return !user || user.is_superuser || (user.permissions ?? []).includes(permission);
}

export const useMyId = () => useAuthStore((s) => s.user?.user_id);

export const useModules = () =>
  useQuery({ queryKey: ["platform", "modules"], queryFn: () => get<ModuleSetting[]>("/platform/modules") });

/** Read first: the server replaces every option, so the ones not changed here must be sent back. */
async function saveModule(module: ModuleName, change: { enabled?: boolean; options?: Record<string, unknown> }) {
  const now = (await get<ModuleSetting[]>("/platform/modules")).find((m) => m.module === module);
  return api.put<ModuleSetting>(`/platform/modules/${module}`, {
    enabled: change.enabled ?? now?.enabled ?? false,
    options: { ...now?.options, ...change.options },
  });
}

export function useSaveModule(module: ModuleName) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (change: { enabled?: boolean; options?: Record<string, unknown> }) => saveModule(module, change),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["platform"] }),
    onError: (err) => notify.error("Couldn't save the module settings", { description: formatApiDetail(err) }),
  });
}

export const usePolicies = (module?: PolicyModule) =>
  useQuery({
    queryKey: ["platform", "policies", module ?? "all"],
    queryFn: () => get<Policy[]>("/platform/policies", { module }),
  });

export const useTags = (tableRef?: string) =>
  useQuery({
    queryKey: ["platform", "tags", tableRef ?? "all"],
    queryFn: () => get<ColumnTag[]>("/platform/tags", { table_ref: tableRef }),
  });

export const useAgents = () =>
  useQuery({ queryKey: ["platform", "agents"], queryFn: () => get<Agent[]>("/platform/agents") });

export const useLakeTables = () =>
  useQuery({ queryKey: ["platform", "lake-tables"], queryFn: () => get<LakeTable[]>("/lake/tables") });

export const useTableRules = () =>
  useQuery({ queryKey: ["platform", "table-rules"], queryFn: () => get<TableRule[]>("/platform/table-rules") });

const OPEN = ["queued", "running"];
export const isOpen = (job: { status: string }) => OPEN.includes(job.status);

/** Looks again every few seconds while a job is waiting or running. */
export const useJobs = (module: ModuleName, kind: string) =>
  useQuery({
    queryKey: ["platform", "jobs", module, kind],
    queryFn: async () => (await get<Job[]>("/platform/jobs", { module, limit: 500 })).filter((j) => j.kind === kind),
    refetchInterval: (query) => (query.state.data?.some(isOpen) ? 5_000 : false),
  });

/** A rule made for another reason must not start upkeep by itself, which is the server's default. */
const NO_UPKEEP: UpkeepSettings = {
  enabled: false,
  target_file_mb: 256,
  keep_snapshots: 20,
  keep_days: 5,
  interval_minutes: 60,
};

type RuleChange = Partial<Pick<TableRule, "person_key" | "region" | "upkeep">>;

/** A table has one rule that several screens share: keep what this one does not change. */
export function useSaveTableRule() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ tableRef, change }: { tableRef: string; change: RuleChange }) => {
      const now = (await get<TableRule[]>("/platform/table-rules")).find((r) => r.table_ref === tableRef.toLowerCase());
      return api.put("/platform/table-rules", {
        table_ref: tableRef,
        connection_id: now?.connection_id ?? null,
        destination_id: now?.destination_id ?? null,
        person_key: now?.person_key ?? null,
        region: now?.region ?? null,
        retention_days: now?.retention_days ?? null,
        upkeep: now?.upkeep ?? NO_UPKEEP,
        ...change,
      });
    },
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["platform"] }),
  });
}
