import { useMutation } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { InlineAlert } from "@/components/ui/inline-alert";
import { StatusBadge } from "@/components/ui/status-badge";
import { QueryError } from "./QueryError";
import type { RuleTest } from "./api";
import { buildRuleTestPayload, type RuleForm } from "./payloads";

type Row = RuleTest["connections"][number];

const COLUMNS: DataTableColumn<Row>[] = [
  { id: "connection", header: "Connection", mobile: "primary", cell: (r) => r.connection_name },
  {
    id: "value",
    header: "Value now",
    numeric: true,
    mono: true,
    mobile: "secondary",
    cell: (r) => r.value ?? <span className="text-faint">Not known</span>,
  },
  {
    id: "met",
    header: "Condition",
    width: "120px",
    mobile: "status",
    cell: (r) =>
      r.condition_met === null ? (
        <StatusBadge kind="neutral" label="Unknown" size="sm" />
      ) : (
        <StatusBadge kind={r.condition_met ? "failed" : "healthy"} label={r.condition_met ? "Over limit" : "OK"} size="sm" />
      ),
  },
];

/** Measures the condition as it stands in the form, without saving anything. */
export function RuleCheck({ form }: { form: RuleForm }) {
  const payload = buildRuleTestPayload(form);
  const check = useMutation({
    mutationFn: async (body: typeof payload) => ({
      of: JSON.stringify(body),
      result: (await api.post<RuleTest>("/alerts/rules/test", body)).data,
    }),
  });
  const ready = form.threshold.trim() !== "" && (form.scope_type === "global" || !!form.scope_id);
  // A result for another condition would mislead.
  const result = check.data?.of === JSON.stringify(payload) ? check.data.result : undefined;

  return (
    <div className="mt-4 space-y-3">
      <Button type="button" variant="outline" size="sm" disabled={!ready} loading={check.isPending} onClick={() => check.mutate(payload)}>
        Check now
      </Button>
      {check.isError && <QueryError what="the present values" error={check.error} onRetry={() => check.mutate(payload)} />}
      {result &&
        (result.connections.length === 0 ? (
          <InlineAlert tone="neutral">No connection is running in this scope, so there is nothing to measure.</InlineAlert>
        ) : (
          <DataTable caption="Values now" data={result.connections} columns={COLUMNS} rowKey={(r) => r.connection_id} />
        ))}
    </div>
  );
}
