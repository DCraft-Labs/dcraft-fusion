import { useState } from "react";
import { Bot, Coins } from "lucide-react";
import { notify } from "@/lib/toast";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Section } from "@/components/ui/section";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useCan, useModules, useSaveModule } from "../api";
import { formatUsd } from "../labels";
import { MODEL, type CostOptions, type EngineOptions } from "./api";
import { useTokens, type CallerRow, type ModelRow, type TeamRow, type TokenSums } from "./tokens";

/** The same numbers for models, teams and callers. */
function sums<T extends TokenSums>(): DataTableColumn<T>[] {
  return [
    { id: "calls", header: "Calls", numeric: true, width: "90px", sortable: true, sortValue: (r) => r.calls, cell: (r) => formatNumber(r.calls) },
    {
      id: "input", header: "Tokens in", numeric: true, width: "140px", sortable: true, sortValue: (r) => r.input_tokens,
      cell: (r) => <>{formatNumber(r.input_tokens)}{r.cached_tokens > 0 && <span className="block text-xs text-muted-foreground">{formatNumber(r.cached_tokens)} from cache</span>}</>,
    },
    { id: "output", header: "Tokens out", numeric: true, width: "120px", sortable: true, sortValue: (r) => r.output_tokens, cell: (r) => formatNumber(r.output_tokens) },
    {
      id: "usd", header: "Cost", numeric: true, width: "130px", mobile: "status", sortable: true, sortValue: (r) => r.usd,
      cell: (r) => (r.unpriced === r.calls ? "Not known" : <>{formatUsd(r.usd)}{r.unpriced > 0 && <span className="block text-xs text-muted-foreground">{formatNumber(r.unpriced)} calls without a price</span>}</>),
    },
  ];
}

const teamColumns: DataTableColumn<TeamRow>[] = [{ id: "team", header: "Team", mobile: "primary", cell: (r) => <span className="font-medium">{r.team}</span> }, ...sums<TeamRow>()];
const callerColumns: DataTableColumn<CallerRow>[] = [
  { id: "caller", header: "Agent or person", mobile: "primary", cell: (r) => <><span className="font-medium">{r.caller}</span>{r.person && <span className="block text-xs text-muted-foreground">for {r.person}</span>}</> },
  ...sums<CallerRow>(),
];

export function TokensPanel({ days }: { days: number }) {
  const query = useTokens(days);
  const canWrite = useCan("platform:write");
  const [pricing, setPricing] = useState<string | null>(null);
  const table = { loading: query.isLoading, error: loadFailed(query) ? query.error ?? true : undefined, onRetry: () => query.refetch() };
  const modelColumns: DataTableColumn<ModelRow>[] = [
    { id: "model", header: "Model", mobile: "primary", cell: (r) => <span className="font-medium">{r.model}</span> },
    ...sums<ModelRow>(),
    ...(canWrite ? [{ id: "price", header: "", width: "110px", cell: (r: ModelRow) => <Button size="sm" variant="outline" onClick={() => setPricing(r.model)}><Coins />Price</Button> }] : []),
  ];
  return (
    <div className="space-y-6">
      <StaleNotice queries={[query]} />
      <Section title="AI models" description="Tokens of every call through the model gateway, as the provider counted them. Calls that go past the gateway are not seen.">
        <DataTable
          caption="AI models" data={query.data?.models} columns={modelColumns} rowKey={(r) => r.model} {...table}
          empty={<EmptyState variant="plain" size="sm" icon={<Bot />} title="No calls yet" description="Calls are counted once agents reach their models through the model gateway." />}
        />
        <p className="mt-3 text-xs text-muted-foreground">
          A cost rule with a daily or monthly budget covers these calls together with queries, unless it names engines. It refuses the next call when the budget is used up; calls that already run can pass it. A new price counts from now on.
        </p>
      </Section>
      {!!query.data?.teams.length && (
        <Section title="By team" description="Teams with people or agents as members. A call of an agent for a person counts for the teams of both.">
          <DataTable caption="AI models by team" data={query.data.teams} columns={teamColumns} rowKey={(r) => r.team} {...table} />
        </Section>
      )}
      {!!query.data?.callers.length && (
        <Section title="By agent and person">
          <DataTable caption="AI models by agent and person" data={query.data.callers} columns={callerColumns} rowKey={(r) => `${r.caller} ${r.person ?? ""}`} {...table} />
        </Section>
      )}
      {pricing !== null && <PriceDialog model={pricing} onClose={() => setPricing(null)} />}
    </div>
  );
}

const PRICES = [
  ["usd_per_million_input", "Tokens in", undefined],
  ["usd_per_million_output", "Tokens out", "Embedding models have none."],
  ["usd_per_million_cached", "Tokens in, from cache", "Empty: the same as tokens in. What a provider adds for writing to its cache is not counted."],
] as const;

/** Mount it only while it is open. */
function PriceDialog({ model, onClose }: { model: string; onClose: () => void }) {
  const options = (useModules().data?.find((m) => m.module === "cost")?.options ?? {}) as CostOptions;
  const save = useSaveModule("cost");
  const engines = options.engines ?? {};
  const key = Object.keys(engines).find((e) => e.toLowerCase() === (MODEL + model).toLowerCase()) ?? MODEL + model;
  const [f, setF] = useState<Record<string, string>>(() => Object.fromEntries(PRICES.map(([k]) => [k, engines[key]?.[k]?.toString() ?? ""])));
  const wrong = (text: string) => (text.trim() && !(Number(text) >= 0) ? "Enter a number, 0 or more" : undefined);
  const invalid = PRICES.some(([k]) => wrong(f[k]));

  const submit = () => {
    const next: EngineOptions = { ...engines[key] };
    for (const [k] of PRICES) {
      if (f[k].trim()) next[k] = Number(f[k]);
      else delete next[k];
    }
    save.mutate({ options: { ...options, engines: { ...engines, [key]: next } } }, { onSuccess: () => { notify.success("Price saved"); onClose(); } });
  };
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Price of {model}</DialogTitle>
          <DialogDescription>USD per million tokens, from the price list or contract of your provider.</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); if (!invalid) submit(); }}>
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't save the price">{formatApiDetail(save.error)}</InlineAlert>}
            <FieldGrid>
              {PRICES.map(([k, label, hint]) => (
                <FormField key={k} label={label} hint={hint} error={wrong(f[k])}>
                  {(control) => <Input {...control} inputMode="decimal" value={f[k]} onChange={(e) => setF({ ...f, [k]: e.target.value })} />}
                </FormField>
              ))}
            </FieldGrid>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={invalid}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
