import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StatusBadge } from "@/components/ui/status-badge";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import { sentence } from "../labels";
import { regionText } from "../policies/describe";

type Mode = "off" | "watch" | "enforce";
interface Key {
  name: string;
  kind: "customer" | "installation" | "lake";
  region: string | null;
  /** False: a person typed the region and nobody can check it. */
  proven: boolean;
  in_use: boolean;
  problem: string | null;
}
interface Keys {
  mode: Mode;
  regions: string[];
  installation_region: string | null;
  /** Whether customers can hold their own keys here. */
  own_keys: boolean;
  keys: Key[];
}

const KEY = ["platform", "residency", "keys"];
const PROTECTS: Record<Key["kind"], string> = {
  customer: "Stored logins and encrypted columns",
  installation: "Stored logins",
  lake: "Files of the destination",
};

function RuleDialog({ now, onClose }: { now: Keys; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [mode, setMode] = useState<Mode>(now.mode);
  const [regions, setRegions] = useState(now.regions.join(", "));
  const [own, setOwn] = useState(now.installation_region ?? "");
  const list = regions.split(/[\s,]+/).filter(Boolean);
  const missing = mode !== "off" && list.length === 0;
  const save = useMutation({
    mutationFn: () => api.put<Keys>("/residency/keys", { mode, regions: list, installation_region: own.trim() || null }).then((r) => r.data),
    onSuccess: (data) => {
      queryClient.setQueryData(KEY, data);
      notify.success("Rule saved");
      onClose();
    },
  });
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Where encryption keys may be</DialogTitle>
          <DialogDescription>For example only in the European Economic Area, or only in India.</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); if (!missing) save.mutate(); }}>
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
            <FormField label="A key somewhere else">
              {(control) => (
                <Select value={mode} onValueChange={(v) => setMode(v as Mode)}>
                  <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="off">Is fine</SelectItem>
                    <SelectItem value="watch">Only raises an alert</SelectItem>
                    <SelectItem value="enforce">Is refused</SelectItem>
                  </SelectContent>
                </Select>
              )}
            </FormField>
            {mode === "enforce" && now.mode !== "enforce" && (
              <InlineAlert tone="warning">No connection can be created, started or changed while a key it depends on is somewhere else. A customer's own key that is not allowed stops all work until another key is chosen.</InlineAlert>
            )}
            <FormField label="Allowed regions" required={mode !== "off"} error={missing ? "Name at least one" : undefined} hint="Such as area:eea, country:in, eu-central-1 or eu-*.">
              {(control) => <Input {...control} value={regions} onChange={(e) => setRegions(e.target.value)} placeholder="area:eea" spellCheck={false} autoCapitalize="off" className="font-mono" />}
            </FormField>
            <FormField label="Region of the key of this installation" optional hint="Whoever runs this installation knows where its ENCRYPTION_KEY is kept. Nobody can check what you type here.">
              {(control) => <Input {...control} value={own} onChange={(e) => setOwn(e.target.value)} placeholder="eu-central-1" spellCheck={false} autoCapitalize="off" className="font-mono" />}
            </FormField>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={missing}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function KeysTable() {
  const canWrite = useCan("platform:write");
  const query = useQuery({ queryKey: KEY, queryFn: () => get<Keys>("/residency/keys") });
  const [editing, setEditing] = useState(false);
  const mode = query.data?.mode ?? "off";
  const columns: DataTableColumn<Key>[] = [
    { id: "name", header: "Key", mobile: "primary", sortable: true, sortValue: (k) => k.name, cell: (k) => <span className="font-medium">{sentence(k.name)}{!k.in_use && <span className="text-muted-foreground"> (not in use)</span>}</span> },
    { id: "protects", header: "Protects", cell: (k) => PROTECTS[k.kind] },
    {
      id: "region", header: "Region", sortable: true, sortValue: (k) => k.region ?? "",
      cell: (k) => k.region ? <span>{k.region}{!k.proven && <span className="text-muted-foreground"> (typed or assumed, not proven)</span>}</span> : <StatusBadge kind="lagging" label="Not known" size="sm" variant="plain" />,
    },
    {
      id: "rule", header: "Rule", mobile: "status",
      cell: (k) => mode === "off" ? <span className="text-faint">No rule</span> :
        k.problem ? <span title={sentence(k.problem)}><StatusBadge kind="failed" label={mode === "enforce" ? "Refused" : "Not allowed, only watched"} size="sm" /></span> :
        <StatusBadge kind="healthy" label="Allowed" size="sm" variant="plain" />,
    },
  ];
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-ui text-muted-foreground">
          {mode === "off" ? "Keys may be anywhere." : `Keys may only be in ${query.data?.regions.map(regionText).join(", ")}.`}
        </p>
        {canWrite && <Button size="sm" variant="outline" disabled={!query.data} onClick={() => setEditing(true)}><KeyRound />Change the rule</Button>}
      </div>
      <DataTable
        caption="Encryption keys and where they are"
        data={query.data?.keys}
        columns={columns}
        rowKey={(k) => `${k.kind}:${k.name}`}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
      />
      {editing && query.data && <RuleDialog now={query.data} onClose={() => setEditing(false)} />}
    </div>
  );
}
