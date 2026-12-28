import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Skeleton } from "@/components/ui/skeleton";
import { get, useCan } from "../api";
import { ModeBadge } from "../components/badges";
import { MODULE_LABEL, count } from "../labels";
import { ruleSentences } from "../policies/describe";
import type { Mode, PolicyModule, PolicyRule } from "../types";

interface PackRule {
  key: string;
  module: PolicyModule;
  name: string;
  rule: PolicyRule;
  law: string;
  why: string;
  check: string;
  module_on: boolean;
  policy_id: string | null;
  mode: Mode | null;
}
interface Pack {
  id: string;
  title: string;
  where: string;
  about: string;
  rules: PackRule[];
}
interface Packs {
  note: string;
  checked: string;
  packs: Pack[];
}

function PackCard({ pack }: { pack: Pack }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const [chosen, setChosen] = useState<string[]>([]);
  const add = useMutation({
    mutationFn: () => api.post<Packs & { created: string[] }>(`/residency/packs/${pack.id}`, { rules: chosen }).then((r) => r.data),
    onSuccess: ({ created }) => {
      queryClient.invalidateQueries({ queryKey: ["platform"] });
      setChosen([]);
      notify.success(`${count(created.length, "rule")} added`, { description: "They only watch. Enforce one from its own page." });
    },
    onError: (err) => notify.error("Couldn't add the rules", { description: formatApiDetail(err) }),
  });
  return (
    <section aria-labelledby={`pack-${pack.id}`} className="space-y-3 rounded-lg border border-border bg-surface-1 p-4">
      <div>
        <h3 id={`pack-${pack.id}`} className="font-medium">{pack.title}</h3>
        <p className="text-xs text-muted-foreground">{pack.where}</p>
      </div>
      <p className="text-ui">{pack.about}</p>
      <ul className="space-y-3">
        {pack.rules.map((r) => (
          <li key={r.key} className="flex items-start gap-3 border-t border-border pt-3">
            {canWrite && !r.policy_id && (
              <input
                type="checkbox"
                className="mt-1 accent-primary"
                aria-label={`Choose: ${r.name}`}
                checked={chosen.includes(r.key)}
                onChange={(e) => setChosen(e.target.checked ? [...chosen, r.key] : chosen.filter((k) => k !== r.key))}
              />
            )}
            <div className="min-w-0 space-y-1 text-ui">
              <div className="flex flex-wrap items-center gap-2 font-medium">
                {r.policy_id ? <Link to={`/policies/${r.policy_id}`} className="hover:underline">{r.name}</Link> : r.name}
                {r.mode && <ModeBadge mode={r.mode} />}
              </div>
              <p>{ruleSentences(r).join(" ")}</p>
              <p className="text-muted-foreground">{r.why} <span className="text-xs">({r.law})</span></p>
              <p className="text-muted-foreground"><span className="font-medium">Check first:</span> {r.check}</p>
              {!r.module_on && <p className="text-warning">{MODULE_LABEL[r.module]} is switched off, so this rule does nothing until you switch it on.</p>}
            </div>
          </li>
        ))}
      </ul>
      {canWrite && pack.rules.some((r) => !r.policy_id) && (
        <Button size="sm" disabled={chosen.length === 0} loading={add.isPending} onClick={() => add.mutate()}>
          {chosen.length ? `Add ${count(chosen.length, "rule")}, watching only` : "Choose rules to add"}
        </Button>
      )}
    </section>
  );
}

/** Ready rules a person reads and chooses. Nothing is added or enforced by itself. */
export function RulePacks() {
  const query = useQuery({ queryKey: ["platform", "residency", "packs"], queryFn: () => get<Packs>("/residency/packs") });
  if (loadFailed(query)) return <ErrorState error={query.error} title="Couldn't load the rules" onRetry={() => query.refetch()} retrying={query.isFetching} />;
  if (!query.data) return <Skeleton className="h-64 w-full" />;
  return (
    <div className="space-y-4">
      <InlineAlert tone="info" title="Help, not legal advice">{query.data.note} The texts were last checked on {query.data.checked}.</InlineAlert>
      <div className="grid items-start gap-4 xl:grid-cols-2">{query.data.packs.map((p) => <PackCard key={p.id} pack={p} />)}</div>
    </div>
  );
}
