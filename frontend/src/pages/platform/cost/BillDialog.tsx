import { useState } from "react";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { CLOUD_LABEL, useAddBill, useNewSecret, type Bill, type Cloud } from "./transfers";

interface Field { key: string; label: string; placeholder?: string; hint?: string; optional?: boolean }

const FIELDS: Record<Cloud, { fields: Field[]; secret: string; secretHint: string; long?: boolean; about: string }> = {
  aws: {
    fields: [
      { key: "bucket", label: "Bucket" }, { key: "region", label: "Region of the bucket", placeholder: "ap-south-1" },
      { key: "prefix", label: "Folder", optional: true }, { key: "export", label: "Name of the export" },
      { key: "username", label: "Access key ID" },
    ],
    secret: "Secret access key", secretHint: "Needs s3:ListBucket and s3:GetObject on the export only.",
    about: "Reads a Data Export of the type CUR 2.0, with resource IDs, or FOCUS 1.0. Choose gzip CSV. FOCUS 1.2 does not say what kind of transfer a charge is.",
  },
  azure: {
    fields: [
      { key: "container", label: "Container", placeholder: "https://account.blob.core.windows.net/container" },
      { key: "prefix", label: "Folder", optional: true }, { key: "export", label: "Name of the export" },
    ],
    secret: "Shared access signature", secretHint: "For the container, with Read and List. Note when it runs out.",
    about: "Reads an export of the type “Cost and usage details (FOCUS)” as CSV, plain or gzip.",
  },
  gcp: {
    fields: [
      { key: "table", label: "Table", placeholder: "project.dataset.gcp_billing_export_resource_v1_…" },
      { key: "location", label: "Location of the dataset", placeholder: "US", hint: "US when empty.", optional: true },
      { key: "project", label: "Project that pays for the reading", hint: "The project of the key when empty.", optional: true },
    ],
    secret: "Service account key (JSON)", secretHint: "Needs BigQuery Data Viewer on the table and BigQuery Job User.", long: true,
    about: "Reads the detailed usage cost export in BigQuery. Google bills each reading, at most 50 GB.",
  },
};

function Secret({ cloud, value, onChange }: { cloud: Cloud; value: string; onChange: (v: string) => void }) {
  const { secret, secretHint, long } = FIELDS[cloud];
  return (
    <FormField label={secret} hint={secretHint} required className="sm:col-span-2">
      {(control) => long
        ? <Textarea {...control} rows={4} autoComplete="off" spellCheck={false} className="font-mono text-xs" value={value} onChange={(e) => onChange(e.target.value)} />
        : <Input {...control} type="password" autoComplete="new-password" value={value} onChange={(e) => onChange(e.target.value)} />}
    </FormField>
  );
}

/** Adds a bill, or takes a new secret for ``bill``. Mount it only while it is open. */
export function BillDialog({ bill, onClose }: { bill?: Bill; onClose: () => void }) {
  const add = useAddBill();
  const renew = useNewSecret();
  const save = bill ? renew : add;
  const [cloud, setCloud] = useState<Cloud>(bill?.cloud ?? "aws");
  const [name, setName] = useState("");
  const [tag, setTag] = useState("fusion-connection");
  const [secret, setSecret] = useState("");
  const [values, setValues] = useState<Record<string, string>>({});
  const { fields, about } = FIELDS[cloud];
  const complete = !!secret.trim() && (!!bill || (!!name.trim() && !!tag.trim() && fields.every((f) => f.optional || values[f.key]?.trim())));

  const submit = () => {
    const done = { onSuccess: onClose };
    if (bill) renew.mutate({ id: bill.cost_bill_id, secret }, done);
    else add.mutate({ name: name.trim(), cloud, tag: tag.trim(), secret, config: Object.fromEntries(fields.map((f) => [f.key, values[f.key]?.trim() ?? ""])) }, done);
  };
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{bill ? `New secret for ${bill.name}` : "Add a cloud bill"}</DialogTitle>
          <DialogDescription>{bill ? "What was read before stays." : "Read once a day. Only charges for moving data are kept, for 400 days."}</DialogDescription>
        </DialogHeader>
        <form className="contents" autoComplete="off" onSubmit={(e) => { e.preventDefault(); if (complete) submit(); }}>
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't save the bill">{formatApiDetail(save.error)}</InlineAlert>}
            {!bill && <InlineAlert tone="info">{about}</InlineAlert>}
            <FieldGrid>
              {!bill && (
                <>
                  <FormField label="Cloud">
                    {(control) => (
                      <Select value={cloud} onValueChange={(v) => { setCloud(v as Cloud); setValues({}); setSecret(""); save.reset(); }}>
                        <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                        <SelectContent>{(Object.keys(FIELDS) as Cloud[]).map((c) => <SelectItem key={c} value={c}>{CLOUD_LABEL[c]}</SelectItem>)}</SelectContent>
                      </Select>
                    )}
                  </FormField>
                  <FormField label="Name" required>
                    {(control) => <Input {...control} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />}
                  </FormField>
                  {fields.map((f) => (
                    <FormField key={f.key} label={f.label} hint={f.hint} optional={f.optional} required={!f.optional}>
                      {(control) => <Input {...control} value={values[f.key] ?? ""} placeholder={f.placeholder} spellCheck={false} onChange={(e) => setValues({ ...values, [f.key]: e.target.value })} />}
                    </FormField>
                  ))}
                  <FormField label={cloud === "gcp" ? "Label" : "Tag"} required hint="Put it on your cloud resources, with the name or ID of a connection as its value.">
                    {(control) => <Input {...control} value={tag} onChange={(e) => setTag(e.target.value)} maxLength={63} spellCheck={false} />}
                  </FormField>
                </>
              )}
              <Secret cloud={cloud} value={secret} onChange={setSecret} />
            </FieldGrid>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!complete}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
