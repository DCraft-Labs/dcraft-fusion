import { useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { Download } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { KeyValue } from "@/components/ui/key-value";
import { Label } from "@/components/ui/label";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useCan, useModules } from "../api";
import { Answer } from "../components/Answer";
import { count } from "../labels";
import { FormDialog } from "./FormDialog";
import { useLedgerCopy, useSend, type LedgerCopySettings } from "./api-more";

function save(data: Blob, name: string) {
  const url = URL.createObjectURL(data);
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  link.click();
  URL.revokeObjectURL(url);
}

function CopyDialog({ now, onClose }: { now: LedgerCopySettings | null; onClose: () => void }) {
  const [form, setForm] = useState({
    bucket: now?.bucket ?? "", prefix: now?.prefix ?? "", region: now?.region ?? "", endpoint: now?.endpoint ?? "",
    access_key: now?.access_key ?? "", secret_key: "", lock_days: String(now?.lock_days ?? 0), every_minutes: String(now?.every_minutes ?? 60),
  });
  const [enabled, setEnabled] = useState(now?.enabled ?? true);
  const send = useSend("Saved. A first copy was written");
  const text = (name: keyof typeof form, label: string, hint?: string, more?: object) => (
    <FormField label={label} hint={hint} required={name === "bucket"} optional={name !== "bucket"}>
      {(control) => <Input {...control} {...more} value={form[name]} onChange={(e) => setForm({ ...form, [name]: e.target.value })} />}
    </FormField>
  );
  const lock = Number(form.lock_days), every = Number(form.every_minutes);
  return (
    <FormDialog
      title="Copy the hash to a bucket"
      description="Use a bucket that people who can change our database cannot write to. Saving writes a first copy as a test."
      submit="Save"
      busy={send.isPending}
      valid={form.bucket.length > 2 && Number.isInteger(lock) && lock >= 0 && Number.isInteger(every) && every >= 5}
      onClose={onClose}
      onSubmit={() =>
        send.mutate({
          method: "put", path: "/privacy/ledger-copy",
          body: {
            bucket: form.bucket.trim(), prefix: form.prefix.trim(), region: form.region.trim() || null, endpoint: form.endpoint.trim() || null,
            access_key: form.access_key.trim() || null, secret_key: form.secret_key || null, lock_days: lock, every_minutes: every, enabled,
          },
        }, { onSuccess: onClose })
      }
    >
      <FieldGrid>{text("bucket", "Bucket")}{text("prefix", "Folder")}</FieldGrid>
      <FieldGrid>{text("region", "Region")}{text("endpoint", "Address", "Only for storage other than Amazon S3.")}</FieldGrid>
      <FieldGrid>
        {text("access_key", "Access key", "Empty uses the sign-in of the server.")}
        {text("secret_key", "Secret key", now?.has_secret ? "Empty keeps the one that is stored." : undefined, { type: "password", autoComplete: "new-password" })}
      </FieldGrid>
      <FieldGrid>
        {text("every_minutes", "Minutes between copies", undefined, { inputMode: "numeric" })}
        {text("lock_days", "Days nobody can delete a copy", "0 for no lock. The bucket must have object lock switched on. A lock cannot be shortened.", { inputMode: "numeric" })}
      </FieldGrid>
      <div className="flex items-center gap-3">
        <Switch id="ledger-copy-on" checked={enabled} onCheckedChange={setEnabled} />
        <Label htmlFor="ledger-copy-on">Write copies</Label>
      </div>
    </FormDialog>
  );
}

interface Compared {
  ok: boolean;
  entries: number;
  copies: number;
  reason: string | null;
}

/** Somebody who can change the database could rewrite the whole ledger. A copy of its hash elsewhere shows it. */
export function LedgerCopy() {
  const on = useModules().data?.find((m) => m.module === "privacy")?.enabled === true;
  const canApprove = useCan("privacy:approve");
  const query = useLedgerCopy(on);
  const [editing, setEditing] = useState(false);
  const compare = useMutation({
    mutationFn: () => api.post<Compared>("/privacy/ledger-copy/check").then((r) => r.data),
    onError: (err) => notify.error("The copies could not be read", { description: formatApiDetail(err) }),
  });
  const download = useMutation({
    mutationFn: async () => {
      const [ledger, program] = await Promise.all([
        api.get<Blob>("/privacy/ledger-export", { responseType: "blob", timeout: 0 }),
        api.get<Blob>("/public/ledger-check.py", { responseType: "blob" }),
      ]);
      save(ledger.data, "evidence-ledger.jsonl");
      save(program.data, "check_ledger.py");
    },
    onError: () => notify.error("The ledger could not be exported"),
  });
  if (!on || query.data === undefined) return null;
  const now = query.data;
  const found = compare.data;
  return (
    <Section
      variant="panel"
      title="Proof outside this product"
      description="Somebody who can change our database could rewrite the whole ledger. A copy of its latest hash in a bucket of yours would show that."
      actions={
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="outline" loading={download.isPending} onClick={() => download.mutate()}><Download />Export with a check program</Button>
          {now && <Button size="sm" variant="outline" loading={compare.isPending} onClick={() => compare.mutate()}>Compare with the copies</Button>}
          {canApprove && <Button size="sm" variant="outline" onClick={() => setEditing(true)}>{now ? "Change" : "Choose a bucket"}</Button>}
        </div>
      }
    >
      <div className="space-y-4">
        {found && (
          <Answer answer={found.ok
            ? { tone: found.copies ? "success" : "neutral", title: `${count(found.entries, "entry", "entries")} match ${count(found.copies, "copy", "copies")} in the bucket` }
            : { tone: "error", title: "The ledger does not match the copies", body: found.reason ?? undefined }} />
        )}
        {now?.error && <InlineAlert tone="error" title="The last copy was not written">{now.error}</InlineAlert>}
        {now ? (
          <KeyValue
            items={[
              { label: "Bucket", value: [now.bucket, now.prefix].filter(Boolean).join("/") },
              { label: "Copies", value: now.enabled ? `Every ${count(now.every_minutes, "minute")}` : "Switched off" },
              { label: "Last copy", value: now.written_at && <>Entry {now.written_seq}, <RelativeTime date={now.written_at} /></> },
              { label: "Locked for", value: now.lock_days ? count(now.lock_days, "day") : "Not locked" },
            ]}
            emptyText="None yet"
          />
        ) : (
          <p className="text-ui text-muted-foreground">No bucket is set.</p>
        )}
      </div>
      {editing && <CopyDialog now={now} onClose={() => setEditing(false)} />}
    </Section>
  );
}
