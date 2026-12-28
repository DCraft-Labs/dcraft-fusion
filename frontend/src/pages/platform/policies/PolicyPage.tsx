import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "react-router-dom";
import { Pause, Pencil, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DetailLoadError, ErrorState, StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { useCan, useModules, usePolicies } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { ModeBadge } from "../components/badges";
import { DecisionsTable } from "../components/DecisionsTable";
import { Subject } from "../components/Subject";
import { MODULE_LABEL } from "../labels";
import type { Mode, Policy } from "../types";
import { EnforceDialog } from "./EnforceDialog";
import { inputOf, useSavePolicy } from "./api";
import { enginesText, ruleSentences, tablesText, toolsText } from "./describe";

const BACK = { to: "/policies", label: "Policies" };

function modeAnswer(p: Policy, moduleOn: boolean | undefined): AnswerText {
  if (p.mode !== "off" && moduleOn === false)
    return { tone: "warning", title: `Not applied: ${MODULE_LABEL[p.module]} is switched off`, body: "The rule starts to work again, in the mode it has now, when the module is switched on." };
  if (p.mode === "enforce") return { tone: "success", title: "Enforced. It acts on real queries and agents" };
  if (p.mode === "watch") return { tone: "info", title: "Watching only. It blocks and masks nothing", body: "It records what it would have done, so that you can enforce it without surprises." };
  return { tone: "neutral", title: "Off. It does nothing and records nothing" };
}

export function PolicyPage() {
  const { id = "" } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = usePolicies();
  const modules = useModules();
  const save = useSavePolicy(id);
  const [asking, setAsking] = useState<"enforce" | "soften" | "delete" | null>(null);
  const [softer, setSofter] = useState<Mode>("watch");
  const p = query.data?.find((x) => x.policy_id === id);
  const moduleOn = modules.data?.find((m) => m.module === p?.module)?.enabled;

  const setMode = (mode: Mode) =>
    save.mutateAsync({ ...inputOf(p!), mode }).then(
      () => notify.success(mode === "enforce" ? "The rule is enforced" : mode === "watch" ? "The rule only watches now" : "The rule is off"),
      (err) => notify.error("Couldn't change the rule", { description: formatApiDetail(err) }),
    );
  const remove = useMutation({
    mutationFn: () => api.delete(`/platform/policies/${id}`),
    onSuccess: () => {
      navigate("/policies", { replace: true });
      queryClient.invalidateQueries({ queryKey: ["platform"] });
      notify.success("Rule deleted");
    },
    onError: (err) => notify.error("Couldn't delete the rule", { description: formatApiDetail(err) }),
  });
  /** Leaving "enforce" lifts a protection, so it is asked. Between watching and off it is not. */
  const leave = (mode: Mode) => {
    if (p?.mode !== "enforce") return void setMode(mode);
    setSofter(mode);
    setAsking("soften");
  };

  if (loadFailed(query))
    return <Page><DetailLoadError error={query.error} what="Rule" backTo="/policies" backLabel="Back to policies" onRetry={() => query.refetch()} /></Page>;
  if (!query.data) return <Page><Skeleton className="h-64 w-full" /></Page>;
  if (!p)
    return (
      <Page>
        <PageHeader title="Rule" back={BACK} />
        <ErrorState title="This rule does not exist" error="It may have been deleted. The evidence ledger still has its history." secondaryAction={<Button asChild variant="outline"><Link to="/policies">Back to policies</Link></Button>} />
      </Page>
    );

  return (
    <Page>
      <PageHeader
        title={p.name}
        back={BACK}
        meta={<ModeBadge mode={p.mode} />}
        actions={
          canWrite && (
            p.mode === "enforce" ? <Button variant="outline" loading={save.isPending} onClick={() => leave("watch")}>Only watch</Button>
            : p.mode === "watch" ? <Button loading={save.isPending} onClick={() => setAsking("enforce")}>Enforce</Button>
            : <Button loading={save.isPending} onClick={() => setMode("watch")}>Start watching</Button>
          )
        }
        secondaryActions={canWrite ? [
          { label: "Edit", icon: <Pencil />, href: `/policies/${id}/edit` },
          ...(p.mode === "off" ? [] : [{ label: "Turn off", icon: <Pause />, onSelect: () => leave("off") }]),
          { label: "Delete", icon: <Trash2 />, destructive: true, onSelect: () => setAsking("delete") },
        ] : []}
      />
      <StaleNotice queries={[query, modules]} />
      <Answer answer={modeAnswer(p, moduleOn)} />
      <Section variant="panel" title="What it does">
        <div className="space-y-5">
          <ul className="list-disc space-y-1 pl-5 text-ui">{ruleSentences(p).map((text) => <li key={text}>{text}</li>)}</ul>
          <KeyValue
            items={[
              { label: "Module", value: MODULE_LABEL[p.module] },
              { label: "Who", value: <span className="break-words">{p.scope.subjects.map((s, i) => <span key={s}>{i > 0 && ", "}<Subject value={s} /></span>)}</span> },
              { label: "Tables", value: tablesText(p.scope) },
              ...(p.module === "cost" ? [] : [{ label: "Tools", value: toolsText(p.scope) }]),
              { label: "Engines", value: enginesText(p.scope) },
              { label: "Version", value: String(p.version) },
              { label: "Changed", value: <RelativeTime date={p.updated_at} /> },
            ]}
          />
        </div>
      </Section>
      {p.module !== "residency" && moduleOn && (
        <Section title="Last 7 days">
          <DecisionsTable module={p.module} policyId={id} />
        </Section>
      )}
      {p.module === "residency" && p.mode === "watch" && (
        <InlineAlert tone="info" action={<Button asChild size="sm" variant="outline"><Link to="/residency">Open residency</Link></Button>}>
          The residency map shows which engines this rule would refuse.
        </InlineAlert>
      )}
      <EnforceDialog policy={asking === "enforce" ? p : null} loading={save.isPending} onClose={() => setAsking(null)} onConfirm={() => setMode("enforce")} />
      <ConfirmDialog
        open={asking === "soften"}
        onOpenChange={(open) => !open && setAsking(null)}
        title={softer === "watch" ? `Stop enforcing ${p.name}?` : `Turn off ${p.name}?`}
        description={`What it blocks or masks now is let through at once. ${softer === "watch" ? "It keeps recording what it would do." : "It records nothing more."}`}
        confirmLabel={softer === "watch" ? "Only watch" : "Turn off"}
        loading={save.isPending}
        onConfirm={() => setMode(softer)}
      />
      <ConfirmDialog
        open={asking === "delete"}
        onOpenChange={(open) => !open && setAsking(null)}
        title={`Delete ${p.name}?`}
        description={`${p.mode === "enforce" ? "What it blocks or masks now is let through at once. " : ""}The evidence ledger keeps the history of the rule.`}
        loading={remove.isPending}
        onConfirm={() => remove.mutateAsync()}
      />
    </Page>
  );
}
