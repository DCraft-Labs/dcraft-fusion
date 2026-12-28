import { useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { Eye, EyeOff } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StatusBadge } from "@/components/ui/status-badge";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useAgents, useCan, useLakeTables, usePolicies, useTags } from "../api";
import { TagBadge } from "../components/badges";
import { TABLE_REF, TableInput } from "../components/TableInput";
import { MASK_LABEL, sentence } from "../labels";
import type { ColumnTag, MaskType } from "../types";

interface PolicyAnswer {
  decision: "allow" | "mask" | "filter" | "deny";
  masks?: { table: string; column: string; type: MaskType }[];
  row_filters?: { table: string; expression: string }[];
  reason?: string;
  /** "<policy id>@<version>" */
  policy?: string;
  watched?: { decision: string; policy: string; reason: string }[];
}

interface Asked {
  tableRef: string | null;
  tool: string | null;
}

interface ColumnRow {
  name: string;
  tag: ColumnTag | null;
  mask: MaskType | null;
}

const ME = "me";

const columns = (denied: boolean): DataTableColumn<ColumnRow>[] => [
  { id: "name", header: "Column", mobile: "primary", mono: true, cell: (c) => <span className="break-all">{c.name}</span> },
  { id: "tag", header: "Tag", width: "160px", cell: (c) => <TagBadge tag={c.tag?.tag ?? null} suggested={c.tag?.confirmed === false} /> },
  {
    id: "seen",
    header: "What they get",
    mobile: "status",
    cell: (c) =>
      denied ? <StatusBadge kind="failed" label="Nothing" size="sm" /> :
      c.mask ? <span className="inline-flex items-center gap-1.5"><EyeOff className="size-3.5" aria-hidden="true" />{MASK_LABEL[c.mask] ?? c.mask}</span> :
      <span className="inline-flex items-center gap-1.5"><Eye className="size-3.5" aria-hidden="true" />The real value</span>,
  },
];

/** Asks the policy service what an agent would get. Nothing is recorded or run. */
export function CheckForm() {
  const agents = useAgents();
  const tables = useLakeTables();
  const policies = usePolicies("access");
  const canCheckOthers = useCan("platform:write");
  const [who, setWho] = useState(ME);
  const [mode, setMode] = useState<"table" | "tool">("table");
  const [table, setTable] = useState("");
  const [tool, setTool] = useState("");
  const [asked, setAsked] = useState<Asked | null>(null);
  const tags = useTags(asked?.tableRef ?? undefined);
  const ready = mode === "table" ? TABLE_REF.test(table.trim()) : /^[^/\s]+\/\S+$/.test(tool.trim());

  const ask = useMutation({
    mutationFn: (q: Asked) =>
      api.post<PolicyAnswer>("/access/check", {
        who: who === ME ? null : `agent:${who}`,
        table_ref: q.tableRef,
        tool: q.tool,
        columns: tables.data?.find((t) => t.table_ref === q.tableRef)?.columns ?? null,
      }).then((r) => r.data),
  });
  const changed = () => ask.reset();
  const submit = () => {
    const q = mode === "table" ? { tableRef: table.trim().toLowerCase(), tool: null } : { tableRef: null, tool: tool.trim() };
    setAsked(q);
    ask.mutate(q);
  };

  const a = ask.data;
  const known = tables.data?.find((t) => t.table_ref === asked?.tableRef)?.columns;
  const tagOf = (column: string): ColumnTag | null => {
    const found = (tags.data ?? []).filter((t) => t.column_name.toLowerCase() === column.toLowerCase());
    return found.find((t) => t.tag !== "none") ?? found[0] ?? null;
  };
  const rows: ColumnRow[] = (known ?? []).map((name) => ({
    name,
    tag: tagOf(name),
    mask: a?.masks?.find((m) => m.column === "*" || m.column.toLowerCase() === name)?.type ?? null,
  }));
  const policyName = (ref: string | undefined) => {
    const id = ref?.split("@")[0];
    return policies.data?.find((p) => p.policy_id === id)?.name;
  };
  const name = who === ME ? "You" : (agents.data?.find((x) => x.external_subject === who)?.name ?? "The agent");
  const title: Record<PolicyAnswer["decision"], string> = {
    allow: `${name} may use all of it`,
    mask: `${name} may use it, with some columns masked`,
    filter: `${name} may use it, with some rows left out`,
    deny: `${name} would be blocked`,
  };

  return (
    <div className="space-y-4">
      <form
        className="max-w-3xl space-y-4"
        onSubmit={(e) => {
          e.preventDefault();
          if (ready) submit();
        }}
      >
        <Tabs value={mode} onValueChange={(v) => { setMode(v as typeof mode); changed(); }}>
          <TabsList variant="pill">
            <TabsTrigger value="table">A table</TabsTrigger>
            <TabsTrigger value="tool">A tool</TabsTrigger>
          </TabsList>
        </Tabs>
        <FieldGrid>
          <FormField label="Who" hint={agents.isError ? "The agents could not be loaded." : canCheckOthers ? undefined : "You may only check your own access."}>
            {(control) => (
              <Select value={who} onValueChange={(v) => { setWho(v); changed(); }}>
                <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value={ME}>Yourself</SelectItem>
                  {canCheckOthers && (agents.data ?? []).filter((x) => x.status === "active").map((x) => (
                    <SelectItem key={x.agent_id} value={x.external_subject}>{x.name}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            )}
          </FormField>
          {mode === "table" ? (
            <FormField label="Table">{(control) => <TableInput {...control} value={table} onChange={(v) => { setTable(v); changed(); }} />}</FormField>
          ) : (
            <FormField label="Tool" hint="The tool server and the tool, as server/tool.">
              {(control) => <Input {...control} value={tool} onChange={(e) => { setTool(e.target.value); changed(); }} placeholder="lake/query" autoComplete="off" spellCheck={false} className="font-mono" />}
            </FormField>
          )}
        </FieldGrid>
        <Button type="submit" loading={ask.isPending} disabled={!ready}>Check</Button>
      </form>
      <div aria-live="polite" className="space-y-3">
        {ask.isError && <InlineAlert tone="error" title="Couldn't check this">{formatApiDetail(ask.error)}</InlineAlert>}
        {a && (
          <>
            <InlineAlert tone={a.decision === "allow" ? "info" : a.decision === "deny" ? "error" : "warning"} title={title[a.decision]}>
              {[a.reason && `${sentence(a.reason)}.`, policyName(a.policy) && `Rule: ${policyName(a.policy)}.`].filter(Boolean).join(" ") || undefined}
            </InlineAlert>
            {a.row_filters?.map((f) => (
              <InlineAlert key={`${f.table}:${f.expression}`} tone="info" title="Only rows where this holds are shown">
                <code className="break-all font-mono text-xs">{f.expression}</code>
              </InlineAlert>
            ))}
            {!!a.watched?.length && (
              <InlineAlert tone="neutral" title="Rules that only watch would do this, if they were enforced">
                <ul className="list-disc space-y-0.5 pl-4">
                  {a.watched.map((w) => <li key={w.policy}>{policyName(w.policy) ?? "A rule"}: {w.decision}{w.reason && `, ${w.reason}`}</li>)}
                </ul>
              </InlineAlert>
            )}
            {asked?.tableRef && tables.data && !known && (
              <InlineAlert tone="warning" title="The columns of this table are not known">
                It was never measured, so the answer holds for the table as a whole. Measure it under Upkeep.
              </InlineAlert>
            )}
            {rows.length > 0 && <DataTable caption="What each column shows" data={rows} columns={columns(a.decision === "deny")} rowKey={(c) => c.name} />}
          </>
        )}
      </div>
    </div>
  );
}
