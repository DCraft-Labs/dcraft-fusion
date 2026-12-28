import { useState } from "react";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { FormField } from "@/pages/connectors/components/FormField";
import { useSaveModule } from "../api";
import type { AccessOptions, Check } from "./options";

const whole = (text: string) => /^\d+$/.test(text.trim()) && Number(text) >= 1 && Number(text) <= 3650;

function CheckSelect({ value, onChange, block, ...control }: { value: Check; onChange: (v: Check) => void; block: string; id?: string }) {
  return (
    <Select value={value} onValueChange={(v) => onChange(v as Check)}>
      <SelectTrigger {...control}><SelectValue /></SelectTrigger>
      <SelectContent>
        <SelectItem value="off">Do not check</SelectItem>
        <SelectItem value="watch">Only alert</SelectItem>
        <SelectItem value="block">{block}</SelectItem>
      </SelectContent>
    </Select>
  );
}

/** Mount it only while it is open. */
export function AccessSettingsDialog({ options, onClose }: { options: AccessOptions; onClose: () => void }) {
  const save = useSaveModule("access");
  const [scanNew, setScanNew] = useState(options.scan_new);
  const [again, setAgain] = useState(String(options.scan_again_days));
  const [keep, setKeep] = useState(String(options.log_keep_days));
  const [changes, setChanges] = useState(options.tool_changes);
  const [answers, setAnswers] = useState(options.tool_answers);
  const valid = whole(again) && whole(keep);
  const shorter = valid && Number(keep) < options.log_keep_days;

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>AI access settings</DialogTitle>
          <DialogDescription>For the scans, the access log and the AI tools.</DialogDescription>
        </DialogHeader>
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (!valid) return;
            save.mutate(
              { options: { scan_new: scanNew, scan_again_days: Number(again), log_keep_days: Number(keep), tool_changes: changes, tool_answers: answers } },
              { onSuccess: () => { notify.success("AI access settings saved"); onClose(); } },
            );
          }}
        >
          <div className="flex items-start gap-3">
            <Switch id="scan-new" checked={scanNew} onCheckedChange={setScanNew} aria-describedby="scan-new-hint" />
            <div className="space-y-1">
              <Label htmlFor="scan-new">Scan tables by themselves</Label>
              <p id="scan-new-hint" className="text-xs text-muted-foreground">New tables and new columns are scanned for personal data as they appear.</p>
            </div>
          </div>
          <FormField label="Scan every table again after (days)" error={whole(again) ? undefined : "Enter 1 to 3650"}>
            {(control) => <Input {...control} inputMode="numeric" value={again} disabled={!scanNew} onChange={(e) => setAgain(e.target.value)} />}
          </FormField>
          <FormField label="Keep the access log for (days)" error={whole(keep) ? undefined : "Enter 1 to 3650"} hint={shorter ? "Older entries are deleted within an hour and cannot be brought back. Export them first if you need them." : undefined}>
            {(control) => <Input {...control} inputMode="numeric" value={keep} onChange={(e) => setKeep(e.target.value)} />}
          </FormField>
          <FormField label="When an AI tool changes its description" hint="A description that gives orders to the model counts as changed, also the first time.">
            {(control) => <CheckSelect {...control} value={changes} onChange={setChanges} block="Hold the tool until a person approves" />}
          </FormField>
          <FormField label="When the answer of a tool gives orders to the model" hint="Finds known ways of writing such orders. An answer without a finding is not proven safe.">
            {(control) => <CheckSelect {...control} value={answers} onChange={setAnswers} block="Hold the answer back" />}
          </FormField>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!valid}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
