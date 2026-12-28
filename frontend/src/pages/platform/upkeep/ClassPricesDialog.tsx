import { useState } from "react";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useModules, useSaveModule } from "../api";
import type { ClassPrices, TableStorage, UpkeepOptions } from "./api";

const PARTS: { key: keyof ClassPrices; label: string }[] = [
  { key: "store", label: "Per GB and month" },
  { key: "read", label: "Per GB read" },
  { key: "move", label: "Per 1,000 files moved" },
];

/** Mount it only while it is open, after the modules have loaded. */
export function ClassPricesDialog({ storage, onClose }: { storage: TableStorage; onClose: () => void }) {
  const saved = (useModules().data?.find((m) => m.module === "upkeep")?.options ?? {}) as UpkeepOptions;
  const save = useSaveModule("upkeep");
  const [texts, setTexts] = useState<Record<string, string>>(() =>
    Object.fromEntries(storage.choices.flatMap((c) => PARTS.map((p) => [`${c.name} ${p.key}`, saved.classes?.[c.name]?.[p.key]?.toString() ?? ""]))));
  const wrong = (text: string) => (text.trim() && !(Number(text) >= 0) ? "Enter a number, or nothing" : undefined);
  const broken = Object.values(texts).some(wrong);

  const submit = () => {
    const classes = { ...saved.classes };
    for (const c of storage.choices)
      classes[c.name] = Object.fromEntries(PARTS.filter((p) => texts[`${c.name} ${p.key}`].trim()).map((p) => [p.key, Number(texts[`${c.name} ${p.key}`])]));
    save.mutate({ options: { ...saved, classes } }, { onSuccess: () => { notify.success("Saved"); onClose(); } });
  };
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Prices of the storage classes</DialogTitle>
          <DialogDescription>In {storage.currency}, for every lake table. Take them from your own storage contract.</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); if (!broken) submit(); }}>
          <DialogBody className="space-y-4">
            {storage.choices.map((c) => (
              <fieldset key={c.name} className="space-y-2">
                <legend className="font-mono text-xs font-medium">{c.name}</legend>
                <FieldGrid>
                  {PARTS.map((p) => (
                    <FormField key={p.key} label={p.label} optional error={wrong(texts[`${c.name} ${p.key}`])}>
                      {(control) => <Input {...control} inputMode="decimal" value={texts[`${c.name} ${p.key}`]} onChange={(e) => setTexts({ ...texts, [`${c.name} ${p.key}`]: e.target.value })} />}
                    </FormField>
                  ))}
                </FieldGrid>
              </fieldset>
            ))}
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={broken}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
