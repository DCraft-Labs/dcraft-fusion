import { useState } from "react";
import { Plug, Plus } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { Input } from "@/components/ui/input";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { FormField } from "@/pages/connectors/components/FormField";
import { useCan } from "../api";
import { FormDialog } from "./FormDialog";
import { LawField } from "./LawField";
import { useIntakes, useSend, type Intake } from "./api-more";

type Created = Intake & { token: string; callback_secret: string | null };

const example = `curl -X POST ${window.location.origin}/api/v1/public/erasures \\
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \\
  -d '{"person": "...", "reference": "case-1042"}'`;

function IntakeDialog({ onClose, onCreated }: { onClose: () => void; onCreated: (made: Created) => void }) {
  const [name, setName] = useState("");
  const [law, setLaw] = useState("");
  const [url, setUrl] = useState("");
  const send = useSend<Created>("");
  return (
    <FormDialog
      title="Connect a system"
      description="It may send erasure requests and ask for their status, nothing else. You count as the person who requested them, so somebody else must approve each one."
      submit="Create a token"
      busy={send.isPending}
      valid={!!name.trim() && (!url || url.startsWith("https://"))}
      onClose={onClose}
      onSubmit={() => send.mutate({ path: "/privacy/intakes", body: { name: name.trim(), law: law || null, callback_url: url.trim() || null } }, { onSuccess: onCreated })}
    >
      <FormField label="Name" required hint="For example OneTrust, DataGrail or your own portal.">
        {(control) => <Input {...control} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />}
      </FormField>
      <LawField value={law} onChange={setLaw} />
      <FormField label="Address for status messages" optional hint="We send the status of each request there when it changes, signed. It must start with https://.">
        {(control) => <Input {...control} value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://" maxLength={1024} />}
      </FormField>
    </FormDialog>
  );
}

function TokenDialog({ made, onClose }: { made: Created; onClose: () => void }) {
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>Copy the token now</DialogTitle>
          <DialogDescription>It is shown only once. If it is lost, revoke it and create another.</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <CodeBlock title="Token" code={made.token} />
          {made.callback_secret && <CodeBlock title="Secret that signs our status messages" code={made.callback_secret} />}
          {made.callback_secret && (
            <p className="text-ui text-muted-foreground">
              X-Signature is sha256= and the HMAC-SHA256 of the X-Timestamp header, a dot, and the message as JSON with sorted keys and no spaces.
            </p>
          )}
          <CodeBlock title="How to send a request" code={example} />
        </DialogBody>
        <DialogFooter><Button onClick={onClose}>I have copied it</Button></DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function IntakesTab() {
  const canApprove = useCan("privacy:approve");
  const query = useIntakes();
  const [adding, setAdding] = useState(false);
  const [made, setMade] = useState<Created | null>(null);
  const [revoking, setRevoking] = useState<Intake | null>(null);
  const revoke = useSend("Token revoked");
  const add = canApprove && <Button size="sm" variant="outline" onClick={() => setAdding(true)}><Plus />Connect a system</Button>;
  const columns: DataTableColumn<Intake>[] = [
    {
      id: "name",
      header: "System",
      mobile: "primary",
      cell: (i) => (
        <div className="space-y-0.5">
          <span className="block font-medium">{i.name}</span>
          {i.callback_url && <span className="block break-all text-xs text-muted-foreground">Status goes to {i.callback_url}</span>}
          {i.callback_error && <span className="block whitespace-normal text-xs text-destructive">The last status message did not arrive: {i.callback_error}</span>}
        </div>
      ),
    },
    { id: "state", header: "Status", width: "130px", mobile: "status", cell: (i) => (i.revoked_at ? <StatusBadge kind="paused" label="Revoked" size="sm" /> : <StatusBadge kind="healthy" label="Can send" size="sm" />) },
    { id: "used", header: "Last request", width: "140px", cell: (i) => <RelativeTime date={i.last_used_at} fallback="Never" className="text-muted-foreground" /> },
  ];
  return (
    <div className="space-y-3">
      {!!query.data?.length && <div className="flex justify-end">{add}</div>}
      <DataTable
        caption="Systems that can send requests"
        data={query.data}
        columns={columns}
        rowKey={(i) => i.privacy_intake_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(i) => canApprove && !i.revoked_at && <Button size="xs" variant="outline" onClick={() => setRevoking(i)}>Revoke</Button>}
        empty={<EmptyState variant="plain" icon={<Plug />} title="No system is connected" description="A privacy portal or a system of your own can send erasure requests here and be told how they go." action={add} />}
      />
      {adding && <IntakeDialog onClose={() => setAdding(false)} onCreated={(m) => { setAdding(false); setMade(m); }} />}
      {made && <TokenDialog made={made} onClose={() => setMade(null)} />}
      <ConfirmDialog
        open={!!revoking}
        onOpenChange={(open) => !open && setRevoking(null)}
        title={`Revoke the token of ${revoking?.name}?`}
        description="It can no longer send requests or ask about them, and gets no more status messages. Requests it has sent go on."
        confirmLabel="Revoke"
        loading={revoke.isPending}
        onConfirm={() => (revoking ? revoke.mutateAsync({ path: `/privacy/intakes/${revoking.privacy_intake_id}/revoke` }) : undefined)}
      />
    </div>
  );
}
