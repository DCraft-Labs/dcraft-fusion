import { useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { formatBytes } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { formatUsd } from "../labels";
import { ENGINE_LABEL, type Estimate } from "./api";

/** Asks what a query would read and cost. The query is not run. */
export function EstimateForm() {
  const [sql, setSql] = useState("");
  const [engine, setEngine] = useState("trino");
  const ask = useMutation({ mutationFn: () => api.post<Estimate>("/cost/estimate", { sql, engine }).then((r) => r.data) });
  const e = ask.data;
  const low = e?.confidence === "low";

  return (
    <div className="max-w-3xl space-y-4">
      <form
        className="space-y-4"
        onSubmit={(ev) => {
          ev.preventDefault();
          if (sql.trim()) ask.mutate();
        }}
      >
        <FormField label="Query" hint="The query is read, not run.">
          {(control) => (
            <Textarea {...control} value={sql} onChange={(ev) => { setSql(ev.target.value); ask.reset(); }} rows={6} spellCheck={false} className="font-mono text-xs" placeholder="SELECT ..." />
          )}
        </FormField>
        <div className="flex flex-wrap items-end gap-3">
          <FormField label="Engine" className="w-48">
            {(control) => (
              <Select value={engine} onValueChange={(v) => { setEngine(v); ask.reset(); }}>
                <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                <SelectContent>
                  {Object.entries(ENGINE_LABEL).filter(([id]) => id !== "storage").map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}
                </SelectContent>
              </Select>
            )}
          </FormField>
          <Button type="submit" loading={ask.isPending} disabled={!sql.trim()}>Estimate</Button>
        </div>
      </form>
      <div aria-live="polite" className="space-y-3">
        {ask.isError && <InlineAlert tone="error" title="Couldn't estimate this query">{formatApiDetail(ask.error)}</InlineAlert>}
        {e && (
          <>
            {low && (
              <InlineAlert tone="warning" title="This is a rough guess">
                The real figures can be far off. A cost rule does not block a query on its total bytes or cost when the estimate is this uncertain.
              </InlineAlert>
            )}
            <KeyValue
              columns={2}
              emptyText="Not known"
              items={[
                { label: "Reads", value: e.bytes === null ? null : `${low ? "Perhaps " : "About "}${formatBytes(e.bytes)}` },
                { label: "Costs", value: e.usd === null ? null : `${low ? "Perhaps " : "About "}${formatUsd(e.usd)}`, hint: e.usd === null ? "Set a price per TB read for this engine." : undefined },
                { label: "Confidence", value: <StatusBadge kind={low ? "lagging" : "healthy"} label={low ? "Low" : "High"} size="sm" /> },
                { label: "Tables", value: (e.tables ?? []).join(", "), mono: true },
                ...(e.reasons?.length ? [{ label: "Why", value: e.reasons.join(". "), span: "full" as const }] : []),
              ]}
            />
          </>
        )}
      </div>
    </div>
  );
}
