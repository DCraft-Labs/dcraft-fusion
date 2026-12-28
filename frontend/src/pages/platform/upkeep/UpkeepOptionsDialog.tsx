import { useState } from "react";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useModules, useSaveModule } from "../api";
import { DEFAULT_GUARD, type UpkeepOptions } from "./api";

/** Mount it only while it is open, after the modules have loaded. */
export function UpkeepOptionsDialog({ onClose }: { onClose: () => void }) {
  const saved = (useModules().data?.find((m) => m.module === "upkeep")?.options ?? {}) as UpkeepOptions;
  const save = useSaveModule("upkeep");
  const [price, setPrice] = useState(saved.price_per_gb_month?.toString() ?? "");
  const [currency, setCurrency] = useState(saved.currency ?? "USD");
  const [guard, setGuard] = useState(String(saved.guard_snapshots ?? DEFAULT_GUARD));

  const priceError = price.trim() && !(Number(price) > 0) ? "Enter a number above 0, or nothing" : undefined;
  const currencyError = /^[A-Z]{3}$/.test(currency) ? undefined : "Three letters, such as USD";
  const limit = Number(guard);
  const guardError = guard.trim() && Number.isInteger(limit) && (limit === 0 || limit >= 100) ? undefined : "0, or a whole number from 100";

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Price and limits</DialogTitle>
          <DialogDescription>For every lake table. Take the price from your own storage contract.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault();
            if (priceError || currencyError || guardError) return;
            save.mutate(
              { options: { ...saved, price_per_gb_month: price.trim() ? Number(price) : null, currency, guard_snapshots: limit } },
              { onSuccess: () => { notify.success("Saved"); onClose(); } },
            );
          }}
        >
          <DialogBody className="space-y-4">
            <FieldGrid>
              <FormField label="Storage price per GB and month" optional hint="Without it, only sizes are shown." error={priceError}>
                {(control) => <Input {...control} inputMode="decimal" value={price} onChange={(e) => setPrice(e.target.value)} />}
              </FormField>
              <FormField label="Currency" error={currencyError}>
                {(control) => <Input {...control} maxLength={3} value={currency} onChange={(e) => setCurrency(e.target.value.toUpperCase())} />}
              </FormField>
            </FieldGrid>
            <FormField
              label="Versions kept of tables without settings of their own"
              hint="Every commit writes the list of all versions again, so a busy table gets slower with each one. Above this number the oldest versions are removed. 0 switches this off."
              error={guardError}
            >
              {(control) => <Input {...control} inputMode="numeric" value={guard} onChange={(e) => setGuard(e.target.value)} />}
            </FormField>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!!(priceError || currencyError || guardError)}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
