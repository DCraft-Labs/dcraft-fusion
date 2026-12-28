import { useState } from "react";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { useSend, useStoreTables, type Collection, type StoreTable } from "./api";

const keyOf = (t: StoreTable) => `${t.destination_id}/${t.dest_schema}/${t.dest_table}`;
const NAME = /^[A-Za-z0-9][A-Za-z0-9 ._-]*$/;

/** Adds a collection, or changes one. Its table stays the same. */
export function CollectionDialog({ saved, onClose }: { saved?: Collection; onClose: () => void }) {
  const tables = useStoreTables();
  const free = tables.data?.filter((t) => !t.helper && !t.collection_id && t.connections.length > 0) ?? [];
  const [table, setTable] = useState("");
  const [name, setName] = useState(saved?.name ?? "");
  const [about, setAbout] = useState(saved?.description ?? "");
  const [perMinute, setPerMinute] = useState(String(saved?.per_minute ?? 60));
  const [enabled, setEnabled] = useState(saved?.enabled ?? true);
  const [logs, setLogs] = useState(saved?.log_questions ?? false);
  const chosen = free.find((t) => keyOf(t) === table);
  const limit = Number(perMinute);
  const limitOk = Number.isInteger(limit) && limit >= 1 && limit <= 6000;
  const nameOk = NAME.test(name.trim());

  const save = useSend(
    async () => {
      const body = { name: name.trim(), description: about.trim(), per_minute: limit, enabled, log_questions: logs };
      if (saved) await api.patch(`/search/collections/${saved.collection_id}`, body);
      else await api.post("/search/collections", { ...body, destination_id: chosen!.destination_id, dest_schema: chosen!.dest_schema, dest_table: chosen!.dest_table });
      onClose();
    },
    "Saved. The search follows within half a minute",
    "The collection was not saved",
  );

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{saved ? `Change ${saved.name}` : "Add a collection"}</DialogTitle>
          <DialogDescription>Rights are always applied. There is no setting that switches them off.</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); save.mutate(undefined); }}>
          <DialogBody className="space-y-4">
            {!saved && tables.data && free.length === 0 && (
              <InlineAlert tone="warning" title="There is no table to choose">Every table with documents is a collection already, or no connection writes into a vector store yet.</InlineAlert>
            )}
            {!saved && (
              <FormField label="Table" required>
                {({ id, ...a11y }) => (
                  <Select value={table} onValueChange={(v) => { setTable(v); if (!name) setName(free.find((t) => keyOf(t) === v)?.dest_table ?? ""); }}>
                    <SelectTrigger id={id} {...a11y}><SelectValue placeholder={tables.isLoading ? "Loading" : "Choose"} /></SelectTrigger>
                    <SelectContent>{free.map((t) => <SelectItem key={keyOf(t)} value={keyOf(t)}>{t.dest_schema}.{t.dest_table} in {t.destination_name}</SelectItem>)}</SelectContent>
                  </Select>
                )}
              </FormField>
            )}
            <FormField label="Name" required hint="Agents and applications search by this name." error={name && !nameOk ? "Use letters, digits, spaces, dots, _ and -" : undefined}>
              {(control) => <Input {...control} value={name} maxLength={100} onChange={(e) => setName(e.target.value)} />}
            </FormField>
            <FormField label="What is in it" optional hint="Agents read this to decide where to look.">
              {(control) => <Textarea {...control} rows={2} maxLength={1000} value={about} onChange={(e) => setAbout(e.target.value)} />}
            </FormField>
            <FormField label="Questions per minute for one caller" error={limitOk ? undefined : "Enter a number between 1 and 6000"}>
              {(control) => <Input {...control} inputMode="numeric" value={perMinute} onChange={(e) => setPerMinute(e.target.value)} />}
            </FormField>
            <FormField label="Keep the text of the questions in the log" hint="Off, the log only says who asked and how much was found. Questions can hold personal data.">
              {({ id, ...a11y }) => <Switch id={id} {...a11y} checked={logs} onCheckedChange={setLogs} />}
            </FormField>
            <FormField label="Can be searched">
              {({ id, ...a11y }) => <Switch id={id} {...a11y} checked={enabled} onCheckedChange={setEnabled} />}
            </FormField>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!nameOk || !limitOk || (!saved && !chosen)}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
