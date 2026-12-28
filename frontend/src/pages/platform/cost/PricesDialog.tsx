import { useState } from "react";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { Disclosure } from "@/pages/connectors/components/Disclosure";
import { useModules, useSaveModule } from "../api";
import { splitList } from "../labels";
import { ENGINE_LABEL, MODEL, engineLabel, type CostOptions, type EngineOptions } from "./api";

type PriceKey = "usd_per_credit" | "usd_per_dbu" | "usd_per_tb" | "usd_per_slot_hour" | "usd_per_node_hour" | "usd_per_rpu_hour";

const PRICES: { key: PriceKey; label: string; hint: string; only?: string; not?: string }[] = [
  { key: "usd_per_credit", label: "Price per credit (USD)", hint: "Turns imported history into money.", only: "snowflake" },
  { key: "usd_per_dbu", label: "Price per DBU (USD)", hint: "Turns imported history into money.", only: "databricks" },
  { key: "usd_per_node_hour", label: "Price per node and hour (USD)", hint: "Shared out over the queries of each hour.", only: "redshift" },
  { key: "usd_per_rpu_hour", label: "Price per RPU hour (USD)", hint: "Turns imported history into money.", only: "redshift_serverless" },
  { key: "usd_per_tb", label: "Price per TB read (USD)", hint: "Used to estimate a query before it runs.", not: "bigquery" },
  { key: "usd_per_tb", label: "Price per TiB billed (USD)", hint: "For on demand queries. BigQuery sells by the TiB (1024 GiB).", only: "bigquery" },
  { key: "usd_per_slot_hour", label: "Price per slot hour (USD)", hint: "For queries that run in a reservation.", only: "bigquery" },
];

type Fields = Record<PriceKey | "default_schema" | "lake_catalogs", string>;

const toFields = (o: EngineOptions = {}): Fields => ({
  usd_per_credit: o.usd_per_credit?.toString() ?? "",
  usd_per_dbu: o.usd_per_dbu?.toString() ?? "",
  usd_per_tb: o.usd_per_tb?.toString() ?? "",
  usd_per_slot_hour: o.usd_per_slot_hour?.toString() ?? "",
  usd_per_node_hour: o.usd_per_node_hour?.toString() ?? "",
  usd_per_rpu_hour: o.usd_per_rpu_hour?.toString() ?? "",
  default_schema: o.default_schema ?? "",
  lake_catalogs: (o.lake_catalogs ?? []).join(", "),
});

const priceError = (text: string) => (text.trim() && !(Number(text) >= 0) ? "Enter a number, 0 or more" : undefined);

function toOptions(before: EngineOptions, f: Fields): EngineOptions {
  const next: EngineOptions = { ...before };
  for (const { key } of PRICES) {
    if (f[key].trim()) next[key] = Number(f[key]);
    else delete next[key];
  }
  if (f.default_schema.trim()) next.default_schema = f.default_schema.trim();
  else delete next.default_schema;
  const catalogs = splitList(f.lake_catalogs);
  if (catalogs.length) next.lake_catalogs = catalogs;
  else delete next.lake_catalogs;
  return next;
}

/** Mount it only while it is open, after the modules have loaded. */
export function PricesDialog({ onClose }: { onClose: () => void }) {
  const options = (useModules().data?.find((m) => m.module === "cost")?.options ?? {}) as CostOptions;
  const save = useSaveModule("cost");
  const saved = options.engines ?? {};
  const names = [...new Set([...Object.keys(ENGINE_LABEL).filter((e) => e !== "storage"), ...Object.keys(saved).filter((e) => !e.startsWith(MODEL))])];
  const [storage, setStorage] = useState(options.storage_usd_per_tb_month?.toString() ?? "");
  const [fields, setFields] = useState(() => Object.fromEntries(names.map((n) => [n, toFields(saved[n])])) as Record<string, Fields>);
  const set = (engine: string, change: Partial<Fields>) => setFields({ ...fields, [engine]: { ...fields[engine], ...change } });
  const invalid = priceError(storage) || names.some((n) => PRICES.some((p) => priceError(fields[n][p.key])));

  const submit = () => {
    const models = Object.entries(saved).filter(([n]) => n.startsWith(MODEL)); // edited under AI models
    const engines = Object.fromEntries([...models, ...
      names.map((n) => [n, toOptions(saved[n] ?? {}, fields[n])] as const).filter(([, o]) => Object.keys(o).length > 0),
    ]);
    save.mutate(
      { options: { engines, storage_usd_per_tb_month: storage.trim() ? Number(storage) : null } },
      {
        onSuccess: () => {
          notify.success("Prices saved", { description: "Imported history gets the new prices with the next import." });
          onClose();
        },
      },
    );
  };

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>Prices and engines</DialogTitle>
          <DialogDescription>Without a price, only bytes and runs are shown. Take the prices from your own contracts.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault();
            if (!invalid) submit();
          }}
        >
          <DialogBody>
            <FormField className="pb-4" label="Storage price per TB and month (USD)" hint="Used for tables nobody reads." error={priceError(storage)}>
              {(control) => <Input {...control} inputMode="decimal" value={storage} onChange={(e) => setStorage(e.target.value)} />}
            </FormField>
            {names.map((engine) => {
              const f = fields[engine];
              const shown = PRICES.filter((p) => (!p.only || p.only === engine) && p.not !== engine);
              const price = shown.map((p) => f[p.key]).find((v) => v.trim());
              return (
                <Disclosure key={engine} title={engineLabel(engine)} summary={price ? `$${price}` : "No price"}>
                  <FieldGrid>
                    {shown.map((p) => (
                      <FormField key={p.label} label={p.label} hint={p.hint} error={priceError(f[p.key])}>
                        {(control) => <Input {...control} inputMode="decimal" value={f[p.key]} onChange={(e) => set(engine, { [p.key]: e.target.value })} />}
                      </FormField>
                    ))}
                    <FormField label="Default schema" optional hint="For tables a query names without a schema.">
                      {(control) => <Input {...control} value={f.default_schema} onChange={(e) => set(engine, { default_schema: e.target.value })} spellCheck={false} />}
                    </FormField>
                    <FormField label="Lake catalogs" optional hint="Names under which this engine sees the lake, with commas. Empty: every catalog.">
                      {(control) => <Input {...control} value={f.lake_catalogs} onChange={(e) => set(engine, { lake_catalogs: e.target.value })} spellCheck={false} />}
                    </FormField>
                  </FieldGrid>
                </Disclosure>
              );
            })}
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!!invalid}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
