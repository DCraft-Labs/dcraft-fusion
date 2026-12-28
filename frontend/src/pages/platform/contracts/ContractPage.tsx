import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Download, Trash2, Waypoints } from "lucide-react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import { downloadFile } from "../components/download";
import { ACTION, cleaned, written, type Body, type Contract, type Draft, type RowAction } from "./api";
import { ContractColumns } from "./ContractColumns";
import { ContractState } from "./ContractState";

export function ContractPage() {
  const { streamId = "" } = useParams<{ streamId: string }>();
  const canWrite = useCan("platform:write");
  const draft = useQuery({
    queryKey: ["platform", "contracts", "draft", streamId],
    queryFn: () => get<Draft>(`/contracts/for-table/${streamId}`),
    retry: false,
  });
  const all = useQuery({ queryKey: ["platform", "contracts", "all"], queryFn: () => get<Contract[]>("/contracts") });
  const id = all.data?.find((c) => c.stream_id === streamId)?.contract_id;
  const one = useQuery({
    queryKey: ["platform", "contracts", "one", id],
    queryFn: () => get<Contract>(`/contracts/${id}`),
    enabled: !!id,
    refetchInterval: 15_000,
  });
  const d = draft.data;

  return (
    <Page>
      <PageHeader
        title={d ? `Contract of ${d.table_ref}` : "Data contract"}
        back={{ to: "/contracts", label: "Data contracts" }}
        meta={d && <span className="text-ui text-muted-foreground">connection <Link to={`/connections/${d.connection_id}`} className="hover:underline">{d.connection_name}</Link>{one.data && ` · responsible: ${one.data.owner?.name ?? "nobody"}`}</span>}
        actions={<Button asChild variant="outline"><Link to={`/lineage/${streamId}`}><Waypoints />Lineage</Link></Button>}
      />
      {draft.isError && <InlineAlert tone="error">{formatApiDetail(draft.error)}</InlineAlert>}
      {one.isError && <InlineAlert tone="error">{formatApiDetail(one.error)}</InlineAlert>}
      {draft.isLoading && <Skeleton className="h-40" />}
      {one.data && <ContractState contract={one.data} canWrite={canWrite} />}
      {d && !d.body && (
        <InlineAlert tone="info" title="The columns are not known yet">The source has not sent them. Come back after the first copy of this table.</InlineAlert>
      )}
      {d?.body && <Editor key={d.number} draft={{ ...d, body: d.body }} contractId={id} canWrite={canWrite} />}
    </Page>
  );
}

function Editor({ draft, contractId, canWrite }: { draft: Draft & { body: Body }; contractId?: string; canWrite: boolean }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [body, setBody] = useState<Body>(written(draft.body));
  const [enabled, setEnabled] = useState(draft.enabled);
  const [reason, setReason] = useState("");
  const [removing, setRemoving] = useState(false);
  const set = (part: Partial<Body>) => setBody((b) => ({ ...b, ...part }));
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["platform", "contracts"] });
  const save = useMutation({
    mutationFn: () => api.put<Contract>(`/contracts/for-table/${draft.stream_id}`, { body: { ...body, columns: cleaned(body.columns) }, enabled, reason: reason.trim(), expected_number: draft.number }),
    onSuccess: async ({ data }) => {
      // The server makes no new version of a contract that says the same as before.
      if (data.number === draft.number) notify.info("Nothing changed, so there is no new version");
      else notify.success(draft.number === 0 ? "Contract saved" : "New version saved");
      setReason("");
      await refresh();
    },
  });
  const remove = useMutation({
    mutationFn: () => api.delete(`/contracts/${contractId}`),
    onSuccess: async () => {
      await refresh();
      notify.success("Contract removed");
      navigate("/contracts");
    },
    onError: (err) => notify.error("The contract was not removed", { description: formatApiDetail(err) }),
  });
  const conflict = (save.error as { response?: { status?: number } } | null)?.response?.status === 409;

  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate();
      }}
    >
      {draft.number === 0 && <InlineAlert tone="info">There is no contract yet. This is a proposal from the present columns: change it and save.</InlineAlert>}
      <FormField label="What this table is" optional>
        {(c) => <Input {...c} value={body.description} maxLength={4000} disabled={!canWrite} onChange={(e) => set({ description: e.target.value })} />}
      </FormField>
      <div className="grid gap-3 md:grid-cols-3">
        <FormField label="When a row breaks a rule">
          {(c) => (
            <Select value={body.on_rows} disabled={!canWrite} onValueChange={(v) => set({ on_rows: v as RowAction })}>
              <SelectTrigger {...c}><SelectValue /></SelectTrigger>
              <SelectContent>{(Object.keys(ACTION) as RowAction[]).map((a) => <SelectItem key={a} value={a}>{ACTION[a]}</SelectItem>)}</SelectContent>
            </Select>
          )}
        </FormField>
        <FormField label="When the columns or the key change" hint="Holding them can stop the whole source.">
          {(c) => (
            <Select value={body.on_schema} disabled={!canWrite} onValueChange={(v) => set({ on_schema: v as Body["on_schema"] })}>
              <SelectTrigger {...c}><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="warn">Only warn</SelectItem>
                <SelectItem value="hold">Hold until somebody decides</SelectItem>
              </SelectContent>
            </Select>
          )}
        </FormField>
        <label className="flex items-center gap-2 text-ui">
          <Switch checked={body.links_hold ?? false} disabled={!canWrite} onCheckedChange={(v) => set({ links_hold: v })} />
          Rows must point at rows that exist (needs the look at links, on the connection's table checks)
        </label>
        <FormField label="Most minutes behind the source" optional hint="Empty: no limit.">
          {(c) => <Input {...c} type="number" min={1} max={525600} disabled={!canWrite} value={body.fresh_minutes ?? ""} onChange={(e) => set({ fresh_minutes: e.target.value ? Number(e.target.value) : null })} />}
        </FormField>
      </div>
      <ContractColumns columns={body.columns} keys={body.keys} readOnly={!canWrite} onColumns={(columns) => set({ columns })} onKeys={(keys) => set({ keys })} />
      {canWrite && (
        <>
          <label className="flex items-center gap-2 text-ui"><Switch checked={enabled} onCheckedChange={setEnabled} aria-label="Contract is checked" />Checked by the writers</label>
          <FormField label="Why this change" optional>
            {(c) => <Input {...c} value={reason} maxLength={1000} onChange={(e) => setReason(e.target.value)} />}
          </FormField>
          {save.isError && (
            <InlineAlert tone="error" title="Not saved" action={conflict && <Button type="button" size="sm" variant="outline" onClick={async () => { save.reset(); await refresh(); }}>Load the newest version</Button>}>
              {formatApiDetail(save.error)}
            </InlineAlert>
          )}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" loading={save.isPending}>{draft.number === 0 ? "Save contract" : "Save new version"}</Button>
            {contractId && (
              <>
                <Button type="button" variant="outline" onClick={() => downloadFile(`/contracts/${contractId}/export`, `${draft.table_ref}.odcs.yaml`)}><Download />Export (ODCS)</Button>
                <Button type="button" variant="ghost" onClick={() => setRemoving(true)}><Trash2 />Remove contract</Button>
              </>
            )}
          </div>
        </>
      )}
      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={`Remove the contract of ${draft.table_ref}?`}
        description="The writers stop checking its rows, and a table that waits goes on. The versions and counts are removed with it."
        confirmLabel="Remove contract"
        loading={remove.isPending}
        onConfirm={() => remove.mutateAsync()}
      />
    </form>
  );
}
