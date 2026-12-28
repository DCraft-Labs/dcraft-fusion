import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { ErrorState } from "@/components/ui/error-state";
import { Section } from "@/components/ui/section";
import { Switch } from "@/components/ui/switch";
import { get, useCan } from "../api";
import type { OneStep } from "./api";

const KEY = ["platform", "upkeep", "one-step"];

/** Showing the changes of one source transaction in all tables at once, for each connection into a lake. */
export function OneStepPanel() {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = useQuery({ queryKey: KEY, queryFn: () => get<OneStep[]>("/upkeep/one-step") });
  const save = useMutation({
    mutationFn: ({ id, on }: { id: string; on: boolean }) => api.put(`/upkeep/one-step/${id}`, { on }),
    onSuccess: (_, { on }) => notify.success(on ? "Switched on" : "Switched off", { description: "The lake writer takes this over within about a minute." }),
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
    onSettled: () => queryClient.invalidateQueries({ queryKey: KEY }),
  });
  if (loadFailed(query)) return <ErrorState title="Couldn't load which connections change tables in one step" error={query.error} onRetry={() => query.refetch()} />;
  if (!query.data?.length) return null;
  return (
    <Section
      variant="panel"
      title="Tables that change together"
      description="Normally each table shows new rows as soon as it can. Switched on, the changes of one source transaction appear in all tables of a connection at the same moment. Changes then wait until their transaction is complete. While tables are loaded for the first time or again, they still differ."
    >
      <ul className="divide-y divide-border-subtle">
        {query.data.map((c) => (
          <li key={c.connection_id} className="flex items-center justify-between gap-4 py-3 first:pt-0 last:pb-0">
            <div className="min-w-0 space-y-0.5">
              <span className="block break-words text-ui font-medium">{c.connection_name}</span>
              <span className="block text-xs text-muted-foreground">{[c.catalog, c.note].filter(Boolean).join(". ")}{c.note ? "." : ""}</span>
            </div>
            <Switch
              checked={c.on}
              disabled={!canWrite || save.isPending || (c.possible === "no" && !c.on)}
              onCheckedChange={(on) => save.mutate({ id: c.connection_id, on })}
              aria-label={`Change the tables of ${c.connection_name} together`}
            />
          </li>
        ))}
      </ul>
      <p className="mt-3 border-t border-border-subtle pt-3 text-xs text-muted-foreground">
        A query that opens its tables one after another can still see two moments when a commit falls between them.
      </p>
    </Section>
  );
}
