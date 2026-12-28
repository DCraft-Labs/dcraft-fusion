import { useState } from "react";
import { notify } from "@/lib/toast";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useModules, useSaveModule } from "../api";
import { FormDialog, Pick } from "./FormDialog";
import { useLaws, type Laws } from "./api-more";

/** Mount it only while it is open. */
export function PrivacySettingsDialog({ onClose }: { onClose: () => void }) {
  const laws = useLaws().data;
  const modules = useModules().data;
  if (!laws || !modules)
    return <FormDialog title="Privacy settings" description="Loading" submit="Save" busy={false} valid={false} onClose={onClose} onSubmit={() => {}}><Skeleton className="h-40 w-full" /></FormDialog>;
  return <SettingsForm laws={laws} removes={modules.find((m) => m.module === "privacy")?.options.erase_may_remove_refs === true} onClose={onClose} />;
}

type Time = { amount: string; unit: "days" | "months" };

function SettingsForm({ laws, removes, onClose }: { laws: Laws; removes: boolean; onClose: () => void }) {
  const save = useSaveModule("privacy");
  const [times, setTimes] = useState<Record<string, Time>>(() =>
    Object.fromEntries(laws.laws.map((l) => [l.law, { amount: String(l.months ?? l.days), unit: l.months ? "months" : "days" }])));
  const [law, setLaw] = useState(laws.default_law);
  const [warn, setWarn] = useState(String(laws.warn_days));
  const [removeRefs, setRemoveRefs] = useState(removes);
  const whole = (text: string, most: number) => /^\d+$/.test(text) && Number(text) >= 1 && Number(text) <= most;
  const ok = (t: Time) => whole(t.amount, t.unit === "months" ? 24 : 730);

  return (
    <FormDialog
      title="Privacy settings"
      description="They apply to requests from now on."
      submit="Save"
      busy={save.isPending}
      valid={Object.values(times).every(ok) && whole(warn, 90)}
      onClose={onClose}
      onSubmit={() =>
        save.mutate(
          {
            options: {
              deadlines: Object.fromEntries(Object.entries(times).map(([id, t]) => [id, { [t.unit]: Number(t.amount) }])),
              default_law: law, warn_days: Number(warn), erase_may_remove_refs: removeRefs,
            },
          },
          { onSuccess: () => { notify.success("Privacy settings saved"); onClose(); } },
        )
      }
    >
      <InlineAlert tone="warning">{laws.statement}</InlineAlert>
      {laws.laws.map((l) => {
        const t = times[l.law];
        return (
          <FormField key={l.law} label={`Time to finish: ${l.name}`} hint={l.note} error={ok(t) ? undefined : "Enter a whole number, at most 24 months or 730 days"}>
            {(control) => (
              <div className="grid grid-cols-2 gap-2">
                <Input {...control} inputMode="numeric" value={t.amount} onChange={(e) => setTimes({ ...times, [l.law]: { ...t, amount: e.target.value } })} />
                <Pick aria-label={`Unit of the time for ${l.name}`} value={t.unit} onChange={(unit) => setTimes({ ...times, [l.law]: { ...t, unit: unit as Time["unit"] } })} options={[["days", "Days"], ["months", "Months"]]} />
              </div>
            )}
          </FormField>
        );
      })}
      <FieldGrid>
        <FormField label="Law when none is chosen">{(control) => <Pick {...control} value={law} onChange={setLaw} options={laws.laws.map((l) => [l.law, l.name])} />}</FormField>
        <FormField label="Days before the deadline to warn" error={whole(warn, 90) ? undefined : "Enter 1 to 90"}>
          {(control) => <Input {...control} inputMode="numeric" value={warn} onChange={(e) => setWarn(e.target.value)} />}
        </FormField>
      </FieldGrid>
      <div className="flex items-start gap-3">
        <Switch id="remove-refs" checked={removeRefs} onCheckedChange={setRemoveRefs} aria-describedby="remove-refs-hint" />
        <div className="space-y-1">
          <Label htmlFor="remove-refs">Erasures may delete branches and tags</Label>
          <p id="remove-refs-hint" className="text-xs text-muted-foreground">Off: a table branch or tag that still holds the person stops the erasure.</p>
        </div>
      </div>
      {removeRefs && (
        <InlineAlert tone="warning">
          An erasure deletes every branch and tag of a table that still holds the person, with everything else on it. That cannot be undone.
        </InlineAlert>
      )}
    </FormDialog>
  );
}
