import { useState } from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { DetailLoadError } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useAgents, useCan, usePolicies } from "../api";
import { ListField } from "../components/ListField";
import { MODULE_LABEL, POLICY_MODULES, splitList } from "../labels";
import type { Policy, PolicyInput, PolicyModule } from "../types";
import { EnforceDialog } from "./EnforceDialog";
import { RuleFields } from "./RuleFields";
import { useSavePolicy } from "./api";
import { check, toForm, toInput, type PolicyForm } from "./form";

function PolicyEditor({ policy, module }: { policy?: Policy; module: PolicyModule }) {
  const navigate = useNavigate();
  const canWrite = useCan("platform:write");
  const agents = useAgents();
  const save = useSavePolicy(policy?.policy_id);
  const [form, setForm] = useState<PolicyForm>(() => toForm(module, policy));
  const [tried, setTried] = useState(false);
  const [enforcing, setEnforcing] = useState<PolicyInput | null>(null);
  const errors = tried ? check(form) : {};
  const change = (c: Partial<PolicyForm>) => setForm({ ...form, ...c });

  const send = (input: PolicyInput) =>
    save.mutateAsync(input).then(
      (saved) => {
        notify.success(policy ? "Rule saved" : "Rule added. It only watches until you enforce it");
        navigate(`/policies/${saved.policy_id}`, { replace: true });
      },
      () => setEnforcing(null),
    );
  const submit = () => {
    setTried(true);
    if (Object.keys(check(form)).length > 0) return;
    const input = toInput(form, policy?.mode ?? "watch");
    if (input.mode === "enforce") setEnforcing(input);
    else send(input);
  };
  const addSubject = (subject: string) =>
    change({ subjects: [...splitList(form.subjects).filter((s) => s !== "*"), subject].join("\n") });

  return (
    <form
      noValidate
      className="max-w-3xl space-y-6"
      onSubmit={(e) => {
        e.preventDefault();
        submit();
      }}
    >
      {!canWrite && <InlineAlert tone="warning">You may not change rules. Ask someone who may change platform settings.</InlineAlert>}
      {save.isError && <InlineAlert tone="error" title="Couldn't save the rule">{formatApiDetail(save.error)}</InlineAlert>}
      {Object.keys(errors).length > 0 && <InlineAlert tone="error">Some fields need your attention.</InlineAlert>}
      <Section variant="panel" title="Rule">
        <div className="space-y-4">
          <FieldGrid>
            <FormField label="Name" required error={errors.name}>
              {(control) => <Input {...control} value={form.name} onChange={(e) => change({ name: e.target.value })} maxLength={255} />}
            </FormField>
            <FormField label="Module" hint={policy ? "A rule stays in its module." : undefined}>
              {(control) => (
                <Select value={form.module} disabled={!!policy} onValueChange={(v) => setForm({ ...toForm(v as PolicyModule), name: form.name })}>
                  <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                  <SelectContent>{POLICY_MODULES.map((m) => <SelectItem key={m} value={m}>{MODULE_LABEL[m]}</SelectItem>)}</SelectContent>
                </Select>
              )}
            </FormField>
          </FieldGrid>
          <RuleFields form={form} errors={errors} change={change} />
        </div>
      </Section>
      <Section variant="panel" title="Whom and what it covers">
        <div className="space-y-4">
          <ListField label="Who" required value={form.subjects} onChange={(subjects) => change({ subjects })} error={errors.subjects} placeholder="*" hint="One per line: * for everyone, role:name, agent:subject or user:ID." />
          {!!agents.data?.length && (
            <FormField label="Add an agent" optional className="max-w-xs">
              {(control) => (
                <Select value="" onValueChange={addSubject}>
                  <SelectTrigger {...control}><SelectValue placeholder="Choose an agent" /></SelectTrigger>
                  <SelectContent>{agents.data.map((a) => <SelectItem key={a.agent_id} value={`agent:${a.external_subject}`}>{a.name}</SelectItem>)}</SelectContent>
                </Select>
              )}
            </FormField>
          )}
          <FieldGrid>
            <ListField label="Tables" value={form.tables} onChange={(tables) => change({ tables })} error={errors.tables} placeholder={"*\nlake.*\nlake.customers"} hint="One per line, as schema.table. * for all." />
            {form.module !== "cost" && (
              <ListField label="Agent tools" optional value={form.tools} onChange={(tools) => change({ tools })} error={errors.tools} placeholder={"crm/*\ncrm/search"} hint="One per line, as server/tool. Empty: no tool." />
            )}
            <ListField label="Engines" optional value={form.engines} onChange={(engines) => change({ engines })} placeholder="trino" hint="One per line. Empty: every engine." />
          </FieldGrid>
        </div>
      </Section>
      <div className="flex flex-wrap justify-end gap-2">
        <Button type="button" variant="outline" disabled={save.isPending} onClick={() => navigate(policy ? `/policies/${policy.policy_id}` : "/policies")}>Cancel</Button>
        <Button type="submit" loading={save.isPending} disabled={!canWrite}>{policy ? "Save" : "Add and watch"}</Button>
      </div>
      <EnforceDialog policy={enforcing} changing loading={save.isPending} onClose={() => setEnforcing(null)} onConfirm={() => (enforcing ? send(enforcing) : Promise.resolve())} />
    </form>
  );
}

export function CreatePolicyPage() {
  const [params] = useSearchParams();
  const module = POLICY_MODULES.find((m) => m === params.get("module")) ?? "cost";
  return (
    <Page>
      <PageHeader title="Add a rule" description="It only watches at first, and changes nothing until you enforce it." back={{ to: "/policies", label: "Policies" }} />
      <PolicyEditor module={module} />
    </Page>
  );
}

export function EditPolicyPage() {
  const { id = "" } = useParams<{ id: string }>();
  const query = usePolicies();
  const policy = query.data?.find((p) => p.policy_id === id);
  if (loadFailed(query) || (query.data && !policy))
    return <Page><DetailLoadError error={query.error ?? "This rule does not exist"} what="Rule" backTo="/policies" backLabel="Back to policies" onRetry={() => query.refetch()} /></Page>;
  return (
    <Page>
      <PageHeader title={policy ? `Edit ${policy.name}` : "Edit rule"} back={{ to: `/policies/${id}`, label: "Rule" }} />
      {policy ? <PolicyEditor key={policy.policy_id} policy={policy} module={policy.module} /> : <Skeleton className="h-96 w-full" />}
    </Page>
  );
}
