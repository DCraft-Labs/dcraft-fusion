import { useState } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { FormField } from "@/pages/connectors/components/FormField";
import { get } from "../api";

interface Metadata {
  FocusVersion: string;
  Departures: string[];
}

function save(name: string, blob: Blob) {
  const url = URL.createObjectURL(blob);
  const a = Object.assign(document.createElement("a"), { href: url, download: name });
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 10_000);
}

const lastMonth = () => {
  const d = new Date();
  return new Date(Date.UTC(d.getUTCFullYear(), d.getUTCMonth() - 1, 1)).toISOString().slice(0, 7);
};

/** One month of cost as a FOCUS file. Mount it only while it is open. */
export function ExportDialog({ onClose }: { onClose: () => void }) {
  const [month, setMonth] = useState(lastMonth);
  const valid = /^20\d\d-(0[1-9]|1[0-2])$/.test(month);
  const about = useQuery({ queryKey: ["platform", "cost", "focus", month], queryFn: () => get<Metadata>("/cost/focus/metadata", { month }), enabled: valid });
  const download = useMutation({
    mutationFn: async () => {
      const csv = await api.get<Blob>("/cost/focus", { params: { month }, responseType: "blob" });
      const version = about.data?.FocusVersion;
      save(`focus-${version}-${month}.csv`, csv.data);
      save(`focus-${version}-${month}.metadata.json`, new Blob([JSON.stringify(about.data, null, 2)], { type: "application/json" }));
    },
    onSuccess: onClose,
    onError: () => notify.error("The export could not be made"),
  });
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Export cost</DialogTitle>
          <DialogDescription>A CSV file in the FOCUS{about.data ? ` ${about.data.FocusVersion}` : ""} format for your FinOps tool, and a second file that describes it.</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <FormField label="Month (UTC)" error={valid ? undefined : "Write it as 2026-11"}>
            {(control) => <Input {...control} type="month" value={month} onChange={(e) => setMonth(e.target.value)} />}
          </FormField>
          {loadFailed(about) && <InlineAlert tone="error" title="Couldn't read what the file would hold" action={<Button size="sm" variant="outline" onClick={() => about.refetch()}>Retry</Button>} />}
          {about.data && (
            <InlineAlert tone="warning" title="The amounts are estimates, not an invoice">
              <ul className="list-disc space-y-1 pl-4">{about.data.Departures.map((d) => <li key={d}>{d}</li>)}</ul>
            </InlineAlert>
          )}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
          <Button type="button" loading={download.isPending} disabled={!valid || !about.data} onClick={() => download.mutate()}>Download</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
