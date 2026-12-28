import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Section } from "@/components/ui/section";
import { get } from "../api";
import { count } from "../labels";
import { WRITER, type Contract, type ContractVersion, type Rule } from "./api";
import { formatExact } from "@/lib/relative";

const when = formatExact;

interface Choice {
  rule: Rule;
  action: "warn" | "aside" | "accept";
  label: string;
  means: string;
}

const choicesFor = (rule: Rule): Choice[] =>
  rule.rule_id === "schema"
    ? [
        { rule, action: "accept", label: "Accept the new columns", means: "The contract takes the columns as they are now, and the table goes on." },
        { rule, action: "warn", label: "Only warn from now on", means: "Changed columns no longer hold the table. It goes on." },
      ]
    : [
        { rule, action: "warn", label: "Write the rows and warn", means: "The waiting rows and later ones that break this rule are written, with a warning." },
        { rule, action: "aside", label: "Set the rows aside", means: "Rows that break this rule go to the dead letter queue and are not written. The others go on." },
      ];

/** What the writers found, and the decisions that wait for a person. */
export function ContractState({ contract, canWrite }: { contract: Contract; canWrite: boolean }) {
  const queryClient = useQueryClient();
  const [choice, setChoice] = useState<Choice | null>(null);
  const versions = useQuery({
    queryKey: ["platform", "contracts", "versions", contract.contract_id, contract.number],
    queryFn: () => get<ContractVersion[]>(`/contracts/${contract.contract_id}/versions`),
  });
  const decide = useMutation({
    mutationFn: (c: Choice) => api.post(`/contracts/${contract.contract_id}/decide`, { rule_id: c.rule.rule_id, action: c.action, expected_number: contract.number }),
    onSuccess: () => notify.success("Saved. The table goes on as soon as the writer has the new version"),
    onError: (err) => notify.error("It was not decided", { description: formatApiDetail(err) }),
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["platform"] }),
  });

  return (
    <>
      {contract.waiting.map((w) => (
        <InlineAlert
          key={w.rule_id}
          tone="error"
          title={`This table waits: ${w.text}`}
          action={canWrite && <span className="flex flex-wrap gap-2">{choicesFor(w).map((c) => <Button key={c.action} size="sm" variant="outline" onClick={() => setChoice(c)}>{c.label}</Button>)}</span>}
        >
          {count(w.rows, "row")} since {when(w.since)}. While a table is held, the whole connection waits. Nothing is lost: the changes stay waiting.
        </InlineAlert>
      ))}
      {contract.columns_differ.length > 0 && (
        <InlineAlert tone="warning" title="The columns are not as agreed">
          <ul className="list-disc pl-4">{contract.columns_differ.map((d) => <li key={d} className="break-all">{d}</li>)}</ul>
          <p>If the source was stopped because of this, decide it on <Link to={`/connections/${contract.connection_id}`} className="underline">the page of the connection</Link>.</p>
        </InlineAlert>
      )}
      <Section title="What was checked">
        <p className="text-ui">
          {count(contract.checked_rows, "row")} checked in the last 30 days with version {contract.number}. {WRITER[contract.writer]}
          {contract.writer_seen_at && `, last seen ${when(contract.writer_seen_at)}`}.
          {contract.body.fresh_minutes != null && (contract.behind_minutes == null ? " How far the copy is behind is not measured." : ` The copy is ${contract.behind_minutes} minutes behind the source.`)}
        </p>
        {contract.broken_rows.length > 0 && (
          <ul className="mt-2 space-y-1 text-ui">
            {contract.broken_rows.map((b) => <li key={b.rule_id}>{b.text}: {count(b.rows, "row")}, last {when(b.last_at)}</li>)}
          </ul>
        )}
        <p className="mt-2 text-xs text-muted-foreground">
          Rows are checked as the source sends them, before the transform steps. Rows set aside are in the <Link to="/dlq" className="underline">dead letter queue</Link> and are not checked again when somebody sends them. Counts can be a little off after a crash.
        </p>
      </Section>
      <Section title="Versions">
        {versions.isError && <InlineAlert tone="error">{formatApiDetail(versions.error)}</InlineAlert>}
        <ul className="space-y-1 text-ui">
          {versions.data?.map((v) => (
            <li key={v.number}>Version {v.number}{!v.enabled && " (off)"} · {when(v.created_at)}{v.reason && ` · ${v.reason}`}</li>
          ))}
        </ul>
      </Section>
      <ConfirmDialog
        open={!!choice}
        onOpenChange={(open) => !open && setChoice(null)}
        title={choice ? `${choice.label}?` : ""}
        description={choice && `${choice.means} This makes a new version of the contract.`}
        confirmLabel={choice?.label ?? "Confirm"}
        destructive={false}
        loading={decide.isPending}
        onConfirm={() => (choice ? decide.mutateAsync(choice) : undefined)}
      />
    </>
  );
}
