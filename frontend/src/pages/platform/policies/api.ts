import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { Policy, PolicyInput } from "../types";

export const inputOf = ({ module, name, scope, rule, mode }: Policy): PolicyInput => ({ module, name, scope, rule, mode });

/** Creates the rule, or replaces the one with this id. */
export function useSavePolicy(id?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: PolicyInput) =>
      (id ? api.put<Policy>(`/platform/policies/${id}`, input) : api.post<Policy>("/platform/policies", input)).then((r) => r.data),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["platform"] }),
  });
}
