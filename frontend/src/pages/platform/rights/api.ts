import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { get } from "../api";

/** One of the two things that are read about rights, with the delay the service measured. */
export interface RightsPart {
  part: "people" | "items";
  label: string;
  /** Everything that happened at the source before this moment has arrived. */
  as_of: string;
  age_seconds: number;
  /** The longest delay of the last hour. */
  worst_seconds: number;
  rounds: number;
}

export interface SourceRightsInfo {
  parts: RightsPart[];
  folders_waiting: number;
  vendor: { note: string; link: string } | null;
  /** Files by what happened to their text. */
  texts: Record<string, number>;
}

export interface Directory {
  source_id: string;
  name: string;
  connector_type: string;
  used: boolean;
  usable: boolean;
  as_of: string | null;
  stale_after_seconds: number;
  people: number;
  groups: number;
  groups_hidden: number;
  worst_seconds: number | null;
  error: string | null;
}

export const DIRECTORY_TYPES = ["okta", "entra"];

export const useSourceRights = (id: string) =>
  useQuery({
    queryKey: ["connect", "rights", id],
    queryFn: () => get<SourceRightsInfo>(`/connect/sources/${id}/rights`),
    refetchInterval: 15_000,
  });

export const useDirectory = (id: string) =>
  useQuery({
    queryKey: ["connect", "directories"],
    queryFn: () => get<Directory[]>("/connect/directories"),
    select: (all) => all.find((d) => d.source_id === id),
    refetchInterval: 15_000,
  });

export function useDirectorySwitch(id: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (used: boolean) => api.put<Directory>(`/connect/directories/${id}`, { used }).then((r) => r.data),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["connect", "directories"] }),
    onError: (err) => notify.error("Couldn't change the directory", { description: formatApiDetail(err) }),
  });
}

export const useWho = (id: string) =>
  useMutation({
    mutationFn: (email: string) =>
      api.post<{ known: boolean; groups: string[] }>(`/connect/directories/${id}/who`, { email }).then((r) => r.data),
  });

/** 42 → "42 seconds", 600 → "10 minutes". */
export function duration(seconds: number): string {
  const say = (n: number, unit: string) => `${n} ${unit}${n === 1 ? "" : "s"}`;
  if (seconds < 120) return say(Math.max(1, Math.round(seconds)), "second");
  if (seconds < 7200) return say(Math.round(seconds / 60), "minute");
  return say(Math.round(seconds / 3600), "hour");
}
