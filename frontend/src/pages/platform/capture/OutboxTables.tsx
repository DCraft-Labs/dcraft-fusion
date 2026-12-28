import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { get } from "../api";

interface OutboxSettings {
  route_column: string;
  payload_column: string;
  table_prefix: string | null;
}

interface OutboxTable {
  stream_id: string;
  table: string;
  settings: OutboxSettings | null;
  default_prefix: string;
  columns: string[];
  not_possible: string;
  tables: string[];
}

/** An event table of an application (an outbox): each new row is copied into the table of its kind. */
export function OutboxTables({ connectionId, canWrite }: { connectionId: string; canWrite: boolean }) {
  const key = ["capture", "outbox", connectionId];
  const found = useQuery({ queryKey: key, queryFn: () => get<OutboxTable[]>(`/capture/connections/${connectionId}/outbox`) });
  const [picked, setPicked] = useState("");
  const list = found.data ?? [];
  if (!list.length) return null;
  const chosen = list.filter((t) => t.settings);
  const open = list.find((t) => t.stream_id === picked && !t.settings);
  return (
    <Section variant="panel" title="Event tables (outbox)">
      <p className="text-ui text-muted-foreground">
        For a table that your application fills with events. Each new row goes to the table named by one of its columns, with the fields of
        its payload as columns. Changes and deletes of the event table are not copied, so your application may mark or remove its rows.
      </p>
      {chosen.map((t) => (
        <OneTable key={t.stream_id} connectionId={connectionId} table={t} canWrite={canWrite} />
      ))}
      {canWrite && list.length > chosen.length && (
        <div className="space-y-1.5 sm:max-w-sm">
          <Label htmlFor="outbox-table">Read a table as events</Label>
          <Select value={picked} onValueChange={setPicked}>
            <SelectTrigger id="outbox-table"><SelectValue placeholder="Choose a table" /></SelectTrigger>
            <SelectContent>
              {list.filter((t) => !t.settings).map((t) => (
                <SelectItem key={t.stream_id} value={t.stream_id}>{t.table}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      )}
      {open && <OneTable key={open.stream_id} connectionId={connectionId} table={open} canWrite={canWrite} />}
    </Section>
  );
}

function OneTable({ connectionId, table, canWrite }: { connectionId: string; table: OutboxTable; canWrite: boolean }) {
  const queryClient = useQueryClient();
  const [value, setValue] = useState<OutboxSettings>(table.settings ?? { route_column: "", payload_column: "", table_prefix: table.default_prefix });
  const url = `/capture/connections/${connectionId}/streams/${table.stream_id}/outbox`;
  const done = (title: string) => () => {
    queryClient.invalidateQueries({ queryKey: ["capture", "outbox", connectionId] });
    notify.success(title);
  };
  const save = useMutation({ mutationFn: () => api.put(url, value), onSuccess: done("Saved") });
  const remove = useMutation({ mutationFn: () => api.delete(url), onSuccess: done("The table is copied as a table again") });
  const id = `outbox-${table.stream_id}`;
  const column = (label: string, field: "route_column" | "payload_column", hint: string) => (
    <div className="space-y-1.5">
      <Label htmlFor={`${id}-${field}`}>{label}</Label>
      <Select value={value[field]} onValueChange={(v) => setValue({ ...value, [field]: v })} disabled={!canWrite}>
        <SelectTrigger id={`${id}-${field}`}><SelectValue placeholder="Choose a column" /></SelectTrigger>
        <SelectContent>
          {table.columns.map((c) => (
            <SelectItem key={c} value={c}>{c}</SelectItem>
          ))}
        </SelectContent>
      </Select>
      <p className="text-xs text-muted-foreground">{hint}</p>
    </div>
  );
  const failed = save.error ?? remove.error;
  return (
    <div className="space-y-3 border-t border-border pt-3">
      <p className="font-mono text-ui text-foreground">{table.table}</p>
      {table.not_possible && !table.settings ? (
        <InlineAlert tone="info">{table.not_possible}</InlineAlert>
      ) : (
        <>
          <div className="grid gap-3 sm:grid-cols-3">
            {column("Kind of event", "route_column", "Its value names the table.")}
            {column("Payload", "payload_column", "A JSON object. A number with a fraction is copied as a floating point number: send money as text.")}
            <div className="space-y-1.5">
              <Label htmlFor={`${id}-prefix`}>Table name starts with</Label>
              <Input id={`${id}-prefix`} value={value.table_prefix ?? ""} disabled={!canWrite} onChange={(e) => setValue({ ...value, table_prefix: e.target.value })} />
              <p className="text-xs text-muted-foreground">Then the kind of event.</p>
            </div>
          </div>
          {table.tables.length > 0 && <p className="text-xs text-muted-foreground">Events were sent to: {table.tables.join(", ")}</p>}
          {!table.settings && <p className="text-xs text-muted-foreground">Rows that were copied before stay in the table they are in.</p>}
          {failed && <InlineAlert tone="error" title="Not saved">{formatApiDetail(failed)}</InlineAlert>}
          {canWrite && (
            <div className="flex gap-2">
              <Button type="button" size="sm" loading={save.isPending} disabled={!value.route_column || !value.payload_column} onClick={() => save.mutate()}>
                Save
              </Button>
              {table.settings && (
                <Button type="button" size="sm" variant="outline" loading={remove.isPending} onClick={() => remove.mutate()}>
                  Copy as a table again
                </Button>
              )}
            </div>
          )}
        </>
      )}
    </div>
  );
}
