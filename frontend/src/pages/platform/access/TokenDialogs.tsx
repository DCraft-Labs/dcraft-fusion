import { useState, type ReactNode } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { get } from "../api";

/** Null: not a token of this customer. */
export type Values = (string | null)[];

const MOST = 1000;

function Frame({ title, description, busy, onClose, children }: { title: string; description: string; busy?: boolean; onClose: () => void; children: ReactNode }) {
  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{description}</DialogDescription>
        </DialogHeader>
        {children}
      </DialogContent>
    </Dialog>
  );
}

export function LetDialog({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const people = useQuery({ queryKey: ["platform", "lineage", "people"], queryFn: () => get<{ user_id: string; name: string }[]>("/lineage/people") });
  const [who, setWho] = useState("");
  const [how, setHow] = useState("second");
  const save = useMutation({
    mutationFn: () => api.put(`/access/tokens/people/${who}`, { alone: how === "alone" }),
    onSuccess: () => { notify.success("Saved"); onDone(); onClose(); },
  });
  return (
    <Frame title="Let somebody turn tokens back" description="Nobody can let themselves. It is written to the ledger." busy={save.isPending} onClose={onClose}>
      <form className="contents" onSubmit={(e) => { e.preventDefault(); if (who) save.mutate(); }}>
        <DialogBody className="space-y-4">
          {people.isError && <InlineAlert tone="error" title="The people could not be loaded">{formatApiDetail(people.error)}</InlineAlert>}
          {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
          <FormField label="Person" required>
            {(control) => (
              <Select value={who} onValueChange={setWho} disabled={!people.data}>
                <SelectTrigger {...control}><SelectValue placeholder="Choose" /></SelectTrigger>
                <SelectContent>{people.data?.map((p) => <SelectItem key={p.user_id} value={p.user_id}>{p.name}</SelectItem>)}</SelectContent>
              </Select>
            )}
          </FormField>
          <FormField label="Each time">
            {(control) => (
              <Select value={how} onValueChange={setHow}>
                <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="second">Another person must approve</SelectItem>
                  <SelectItem value="alone">A reason is enough</SelectItem>
                </SelectContent>
              </Select>
            )}
          </FormField>
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
          <Button type="submit" loading={save.isPending} disabled={!who}>Save</Button>
        </DialogFooter>
      </form>
    </Frame>
  );
}

export function TurnBackDialog({ alone, onClose, onDone }: { alone: boolean; onClose: () => void; onDone: (values: Values | null) => void }) {
  const [text, setText] = useState("");
  const [reason, setReason] = useState("");
  const tokens = text.split(/[\s,]+/).filter(Boolean);
  const bad = tokens.find((t) => !/^tk1\.[A-Za-z0-9_-]+$/.test(t));
  const error = bad ? "Every token starts with tk1." : tokens.length > MOST ? `At most ${MOST} at a time` : undefined;
  const ready = tokens.length > 0 && !error && reason.trim().length >= 5;
  const ask = useMutation({
    mutationFn: () => api.post<{ values: Values | null }>("/access/tokens/open", { values: tokens, reason: reason.trim() }).then((r) => r.data.values),
    onSuccess: (values) => {
      if (!values) notify.success("Asked. You can see the values once another person has approved");
      onDone(values);
    },
    gcTime: 0,
  });
  return (
    <Frame title="Turn tokens back" description={alone ? "The values are shown once." : "Another person has to approve first. Then you can see the values once."} busy={ask.isPending} onClose={onClose}>
      <form className="contents" onSubmit={(e) => { e.preventDefault(); if (ready) ask.mutate(); }}>
        <DialogBody className="space-y-4">
          {ask.isError && <InlineAlert tone="error" title="Couldn't turn them back">{formatApiDetail(ask.error)}</InlineAlert>}
          <FormField label="Tokens" required error={error} hint="One per line, as they are in the table.">
            {(control) => <Textarea {...control} value={text} onChange={(e) => setText(e.target.value)} rows={4} spellCheck={false} className="font-mono" />}
          </FormField>
          <FormField label="Why" required hint="Others can read it, so do not name the person whose data it is.">
            {(control) => <Input {...control} value={reason} onChange={(e) => setReason(e.target.value)} maxLength={1000} />}
          </FormField>
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose} disabled={ask.isPending}>Cancel</Button>
          <Button type="submit" loading={ask.isPending} disabled={!ready}>{alone ? "Show the values" : "Ask"}</Button>
        </DialogFooter>
      </form>
    </Frame>
  );
}

export function ValuesDialog({ values, onClose }: { values: Values; onClose: () => void }) {
  return (
    <Frame title="The values" description="They are shown only now. In the order of the tokens." onClose={onClose}>
      <DialogBody>
        <ol className="max-h-80 list-decimal space-y-1 overflow-auto pl-6 font-mono text-xs">
          {values.map((v, i) => <li key={i} className="[overflow-wrap:anywhere]">{v ?? <span className="font-sans text-muted-foreground">Not a token of yours, or damaged</span>}</li>)}
        </ol>
      </DialogBody>
      <DialogFooter><Button onClick={onClose}>Close</Button></DialogFooter>
    </Frame>
  );
}
