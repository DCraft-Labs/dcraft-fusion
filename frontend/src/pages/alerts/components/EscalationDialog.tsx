import { useState, type FormEvent } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { CHANNEL_LABEL, SEVERITIES } from "./alert-options";
import { severityLabel } from "./alert-options";
import type { Channel, Escalation } from "./api";
import { buildEscalationPayload, validateEscalation, EMPTY_ESCALATION_FORM, type EscalationForm } from "./payloads";

function formOf(step: Escalation | null, channels: Channel[]): EscalationForm {
  if (!step) return EMPTY_ESCALATION_FORM;
  return {
    name: step.escalation_name,
    min_severity: step.min_severity,
    after_minutes: String(step.after_minutes),
    repeat_minutes: step.repeat_minutes ? String(step.repeat_minutes) : "",
    channels: step.channel_ids.filter((id) => channels.some((c) => c.channel_id === id)), // deleted ones go
    is_active: step.is_active,
  };
}

/** Add a step, or change one. Mounted anew for each step. */
export function EscalationDialog({ step, channels, onClose }: { step: Escalation | null; channels: Channel[]; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [form, setForm] = useState(() => formOf(step, channels));
  const [submitted, setSubmitted] = useState(false);
  const set = (patch: Partial<EscalationForm>) => setForm((prev) => ({ ...prev, ...patch }));
  const errors = submitted ? validateEscalation(form) : {};

  const save = useMutation({
    mutationFn: () => {
      const body = buildEscalationPayload(form);
      return step ? api.put(`/alerts/escalations/${step.escalation_id}`, body) : api.post("/alerts/escalations", body);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["alerts", "escalations"] });
      onClose();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setSubmitted(true);
    if (Object.keys(validateEscalation(form)).length === 0) save.mutate();
  };
  const problem = (key: string) => errors[key] && <p className="text-xs text-destructive">{errors[key]}</p>;

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-lg">
        <form onSubmit={submit} noValidate className="contents">
          <DialogHeader>
            <DialogTitle>{step ? "Change step" : "Add escalation step"}</DialogTitle>
            <DialogDescription>Applies to alerts that are raised from now on.</DialogDescription>
          </DialogHeader>
          <DialogBody className="space-y-4">
            {save.isError && (
              <InlineAlert tone="error" title="Couldn't save the step">
                {formatApiDetail(save.error)}
              </InlineAlert>
            )}
            <div className="space-y-1.5">
              <Label htmlFor="esc-name" required>Name</Label>
              <Input id="esc-name" value={form.name} maxLength={255} onChange={(e) => set({ name: e.target.value })} placeholder="Head of the team" aria-invalid={!!errors.name} />
              {problem("name")}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="esc-severity">For alerts that are at least</Label>
              <Select value={form.min_severity} onValueChange={(v) => set({ min_severity: v })}>
                <SelectTrigger id="esc-severity"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {SEVERITIES.map((s) => (
                    <SelectItem key={s} value={s}>{severityLabel(s)}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="esc-after" required>Not confirmed for (minutes)</Label>
                <Input id="esc-after" type="number" min="1" value={form.after_minutes} onChange={(e) => set({ after_minutes: e.target.value })} aria-invalid={!!errors.after_minutes} />
                {problem("after_minutes")}
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="esc-repeat" optional>Tell again every (minutes)</Label>
                <Input id="esc-repeat" type="number" min="5" value={form.repeat_minutes} onChange={(e) => set({ repeat_minutes: e.target.value })} placeholder="Only once" aria-invalid={!!errors.repeat_minutes} />
                {problem("repeat_minutes")}
              </div>
            </div>
            <fieldset className="space-y-2">
              <legend className="text-ui font-medium text-foreground">Tell these channels</legend>
              {channels.length === 0 && <p className="text-ui text-muted-foreground">There is no channel yet.</p>}
              {channels.map((c) => (
                <label key={c.channel_id} className="flex min-w-0 cursor-pointer items-center gap-2.5 text-ui">
                  <input
                    type="checkbox"
                    className="accent-primary"
                    checked={form.channels.includes(c.channel_id)}
                    onChange={(e) =>
                      set({ channels: e.target.checked ? [...form.channels, c.channel_id] : form.channels.filter((id) => id !== c.channel_id) })
                    }
                  />
                  <span className="min-w-0 truncate">{c.channel_name}</span>
                  <span className="ml-auto text-xs text-muted-foreground">
                    {CHANNEL_LABEL[c.channel_type] ?? c.channel_type}
                    {!c.is_active && ", disabled"}
                  </span>
                </label>
              ))}
              {problem("channels")}
            </fieldset>
            <label className="flex cursor-pointer items-center gap-2.5 text-ui">
              <input type="checkbox" className="accent-primary" checked={form.is_active} onChange={(e) => set({ is_active: e.target.checked })} />
              Active
            </label>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" loading={save.isPending}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
