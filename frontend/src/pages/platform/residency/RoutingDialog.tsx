import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { get } from "../api";
import { count, sentence } from "../labels";
import type { EngineRegion } from "./EnginesDialog";

type Mode = "off" | "watch" | "enforce";
interface Routing {
  mode: Mode;
  shared_tables: string[];
  tables: number;
  /** Tables no engine may read, only known while it is on. */
  without_engine: { table_ref: string; reason: string }[];
}

const words = (text: string) => text.split(/[\s,]+/).filter(Boolean);
const isSql = (name: string) => name === "trino" || name.startsWith("trino-");

function Form({ now, engines, onClose }: { now: Routing; engines: EngineRegion[]; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [mode, setMode] = useState<Mode>(now.mode);
  const [shared, setShared] = useState(now.shared_tables.join("\n"));
  const [serves, setServes] = useState<Record<string, string>>(Object.fromEntries(engines.map((e) => [e.engine, (e.serves ?? []).join(", ")])));
  const sql = engines.filter((e) => isSql(e.engine));
  const tables = words(shared);
  const bad = tables.find((t) => !/^[^.\s]+\.[^.\s]+$/.test(t));
  const save = useMutation({
    mutationFn: async () => {
      await api.put("/residency/engines", engines.map((e) => ({ engine: e.engine, region: e.region, serves: words(serves[e.engine] ?? "") })));
      await api.put("/residency/routing", { mode, shared_tables: tables });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform"] });
      notify.success("Routing by region saved");
      onClose();
    },
  });

  return (
    <form className="contents" onSubmit={(e) => { e.preventDefault(); if (!bad) save.mutate(); }}>
      <DialogBody className="space-y-4">
        {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
        {sql.length < 2 && <InlineAlert tone="info" title="There is only one region with an SQL engine">Add the Trino of each region to the SQL gateway first, then its region under Where engines run, as trino-name.</InlineAlert>}
        <FormField label="A query over tables of two regions">
          {(control) => (
            <Select value={mode} onValueChange={(v) => setMode(v as Mode)}>
              <SelectTrigger {...control}><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="off">Do not look at regions</SelectItem>
                <SelectItem value="watch">Choose the engine by region, only log the rest</SelectItem>
                <SelectItem value="enforce">Choose the engine by region, refuse the rest</SelectItem>
              </SelectContent>
            </Select>
          )}
        </FormField>
        {mode === "enforce" && now.mode !== "enforce" && <InlineAlert tone="warning">Every table without a known region is refused too. Watch first, and look in the access log for what would stop.</InlineAlert>}
        <FormField label="Tables that may be read from another region" optional error={bad ? `${bad} is not schema.table` : undefined} hint="Tables that already hold masked or summed data, one per line, such as sums.*. Only columns that were checked and are not personal can be read this way.">
          {(control) => <Textarea {...control} value={shared} onChange={(e) => setShared(e.target.value)} rows={3} spellCheck={false} className="font-mono" />}
        </FormField>
        <p className="text-xs text-muted-foreground">
          A mask or a sum inside the query itself does not help: the engine works it out after it has read the values. The file of a table also holds the smallest and largest value of each column, so keep released tables apart from those with personal data.
        </p>
        {sql.map((e) => (
          <FormField key={e.engine} label={`${e.engine} in ${e.region} also reads`} optional hint="Other regions, such as eu-*, country:de or area:eea.">
            {(control) => <Input {...control} value={serves[e.engine] ?? ""} onChange={(ev) => setServes({ ...serves, [e.engine]: ev.target.value })} placeholder="only its own region" spellCheck={false} autoCapitalize="off" className="font-mono" />}
          </FormField>
        ))}
        {now.mode !== "off" && (now.without_engine.length === 0 ? (
          <InlineAlert tone="success">Each of the {formatNumber(now.tables)} tables has an engine in its region.</InlineAlert>
        ) : (
          <InlineAlert tone="warning" title={`${count(now.without_engine.length, "table")} of ${formatNumber(now.tables)} ${now.without_engine.length === 1 ? "has" : "have"} no engine`}>
            <ul className="max-h-40 space-y-1 overflow-auto">
              {now.without_engine.slice(0, 100).map((t) => <li key={t.table_ref}>{sentence(t.reason)}</li>)}
            </ul>
          </InlineAlert>
        ))}
      </DialogBody>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
        <Button type="submit" loading={save.isPending} disabled={!!bad}>Save</Button>
      </DialogFooter>
    </form>
  );
}

/** Mount it only while it is open. */
export function RoutingDialog({ engines, onClose }: { engines: EngineRegion[]; onClose: () => void }) {
  const query = useQuery({ queryKey: ["platform", "residency", "routing"], queryFn: () => get<Routing>("/residency/routing"), gcTime: 0 });
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Routing by region</DialogTitle>
          <DialogDescription>The SQL gateway sends each query to the engine in the region where its tables are stored.</DialogDescription>
        </DialogHeader>
        {query.isError && <InlineAlert tone="error" title="Couldn't load the setting">{formatApiDetail(query.error)}</InlineAlert>}
        {query.data && <Form now={query.data} engines={engines} onClose={onClose} />}
      </DialogContent>
    </Dialog>
  );
}
