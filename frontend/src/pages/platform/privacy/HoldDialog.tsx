import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { errorStatus, formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { TABLE_REF, TableInput } from "../components/TableInput";
import { count } from "../labels";
import type { Hold } from "./api";

/** As with an erasure, the person's value lives only in this form. Mount it only while it is open. */
export function HoldDialog({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const [person, setPerson] = useState("");
  const [table, setTable] = useState("");
  const [ends, setEnds] = useState("");
  const [reason, setReason] = useState("");
  const [sending, setSending] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);
  const tableOk = !table.trim() || TABLE_REF.test(table.trim());
  const endsOk = !ends || new Date(ends) > new Date();
  const everything = !person.trim() && !table.trim();

  const submit = async () => {
    setSending(true);
    setProblem(null);
    try {
      const { data } = await api.post<Hold>("/privacy/holds", {
        reason: reason.trim(),
        person: person.trim() || null,
        table_ref: table.trim() || null,
        ends_at: ends ? new Date(ends).toISOString() : null,
      });
      setPerson("");
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      const running = data.erasures_already_running?.length ?? 0;
      if (running > 0)
        notify.warning("Legal hold set, but not in time for everything", {
          description: `${count(running, "erasure")} had already started. Tables being rewritten may still finish.`,
        });
      else notify.success("Legal hold set");
      onClose();
    } catch (err) {
      const status = errorStatus(err);
      const refused = status !== undefined && status < 500;
      if (!refused) setPerson("");
      setProblem(refused ? formatApiDetail(err) : "The server did not answer properly, so the hold may exist. Look at the list before you send it again.");
      setSending(false);
    }
  };

  return (
    <Dialog open onOpenChange={(open) => !open && !sending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Set a legal hold</DialogTitle>
          <DialogDescription>While it applies, no erasure can remove what it covers. Releasing it takes two people.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          autoComplete="off"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          <DialogBody className="space-y-4">
            {problem && <InlineAlert tone="error" title="The hold was not accepted">{problem}</InlineAlert>}
            <FormField label="Person" optional hint="Exactly as in the person key column. Empty covers every person. It is stored as a hash and never shown again.">
              {(control) => (
                <Input {...control} value={person} onChange={(e) => setPerson(e.target.value)} maxLength={512} autoComplete="off" autoCapitalize="off" autoCorrect="off" spellCheck={false} data-1p-ignore data-lpignore="true" />
              )}
            </FormField>
            <FormField label="Table" optional hint="Empty covers every table." error={tableOk ? undefined : "Write it as schema.table"}>
              {(control) => <TableInput {...control} value={table} onChange={setTable} />}
            </FormField>
            <FormField label="Ends" optional hint="Empty means until it is released." error={endsOk ? undefined : "Choose a time in the future"}>
              {(control) => <Input {...control} type="datetime-local" value={ends} onChange={(e) => setEnds(e.target.value)} />}
            </FormField>
            <FormField label="Reason" required hint="Do not write the person's name or number here.">
              {(control) => <Textarea {...control} value={reason} onChange={(e) => setReason(e.target.value)} maxLength={2000} rows={3} />}
            </FormField>
            {everything && <InlineAlert tone="warning">Without a person and a table, this hold stops every erasure.</InlineAlert>}
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={sending}>Cancel</Button>
            <Button type="submit" loading={sending} disabled={!reason.trim() || !tableOk || !endsOk}>Set hold</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
