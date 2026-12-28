import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import { api } from "@/lib/api";
import { errorStatus, formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { LawField } from "./LawField";
import type { Erasure } from "./api";

/**
 * The person's value lives only in this form: not in the query cache, the address or a message, and it is
 * dropped as soon as the server may have taken it. Mount it only while it is open.
 */
export function RequestErasureDialog({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [person, setPerson] = useState("");
  const [reason, setReason] = useState("");
  const [law, setLaw] = useState("");
  const [sending, setSending] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  const submit = async () => {
    setSending(true);
    setProblem(null);
    try {
      const { data } = await api.post<Erasure>("/privacy/erasures", { person: person.trim(), reason: reason.trim(), law: law || null });
      setPerson("");
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      notify.success("Erasure requested", { description: "Another person must approve it before anything is erased." });
      onClose();
      navigate(`/privacy/${data.erasure_request_id}`);
    } catch (err) {
      const status = errorStatus(err);
      const refused = status !== undefined && status < 500;
      if (!refused) setPerson("");
      setProblem(refused ? formatApiDetail(err) : "The server did not answer properly, so the request may exist. Look at the list before you send it again.");
      setSending(false);
    }
  };

  return (
    <Dialog open onOpenChange={(open) => !open && !sending && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>Request an erasure</DialogTitle>
          <DialogDescription>
            Nothing is erased until another person approves it. The value you enter is encrypted and never shown again.
          </DialogDescription>
        </DialogHeader>
        <form
          className="space-y-4"
          autoComplete="off"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          {problem && <InlineAlert tone="error" title="The request was not accepted">{problem}</InlineAlert>}
          <FormField label="Person" required hint="Exactly as in the person key column, for example the customer number. Upper and lower case do not matter.">
            {(control) => (
              <Input
                {...control}
                value={person}
                onChange={(e) => setPerson(e.target.value)}
                maxLength={512}
                autoComplete="off"
                autoCapitalize="off"
                autoCorrect="off"
                spellCheck={false}
                data-1p-ignore
                data-lpignore="true"
              />
            )}
          </FormField>
          <FormField label="Reason" required hint="Kept after the erasure. Do not write the person's name or number here; use a ticket number.">
            {(control) => <Textarea {...control} value={reason} onChange={(e) => setReason(e.target.value)} maxLength={2000} rows={3} />}
          </FormField>
          <LawField value={law} onChange={setLaw} />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={sending}>Cancel</Button>
            <Button type="submit" loading={sending} disabled={!person.trim() || !reason.trim()}>Request erasure</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
