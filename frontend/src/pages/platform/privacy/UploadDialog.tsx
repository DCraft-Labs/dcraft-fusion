import { useState } from "react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { useQueryClient } from "@tanstack/react-query";
import { notify } from "@/lib/toast";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { count } from "../labels";
import { FormDialog } from "./FormDialog";
import { LawField } from "./LawField";

interface Outcome {
  people: number;
  taken: number;
  refused: { line: number; reason: string; already: boolean }[];
}
const SHOWN = 20;

/** The file is read in the browser, sent, and kept nowhere here. Mount it only while it is open. */
export function UploadDialog({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const [csv, setCsv] = useState("");
  const [reason, setReason] = useState("");
  const [law, setLaw] = useState("");
  const [checked, setChecked] = useState<Outcome | null>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);

  const changed = () => {
    setChecked(null);
    setProblem(null);
  };
  const send = async (save: boolean) => {
    setBusy(true);
    setProblem(null);
    try {
      const { data } = await api.post<Outcome>("/privacy/erasures/upload", { csv, reason: reason.trim(), law: law || null, save });
      if (!save) setChecked(data);
      else {
        queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
        notify.success(`${count(data.taken, "erasure")} requested`, { description: "Another person must approve them before anything is erased." });
        onClose();
      }
    } catch (err) {
      setProblem(formatApiDetail(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <FormDialog
      title="Request erasures from a file"
      description="A CSV file whose first line names the columns. 'person' is needed; 'reason', 'law' and 'reference' can be added. At most 5,000 people."
      submit={checked ? `Request ${count(checked.taken, "erasure")}` : "Check the file"}
      busy={busy}
      valid={!!csv && !!reason.trim() && (!checked || checked.taken > 0)}
      onSubmit={() => send(!!checked)}
      onClose={onClose}
    >
      {problem && <InlineAlert tone="error" title="The file was not accepted">{problem}</InlineAlert>}
      <FormField label="File" required>
        {(control) => (
          <Input
            {...control}
            type="file"
            accept=".csv,text/csv"
            onChange={async (e) => {
              changed();
              setCsv((await e.target.files?.[0]?.text()) ?? "");
            }}
          />
        )}
      </FormField>
      <FormField label="Reason" required hint="For every line without a reason of its own. It is kept after the erasure, so do not name people.">
        {(control) => <Textarea {...control} value={reason} rows={2} maxLength={2000} onChange={(e) => { changed(); setReason(e.target.value); }} />}
      </FormField>
      <LawField value={law} onChange={(l) => { changed(); setLaw(l); }} />
      {checked && (
        <InlineAlert tone={checked.refused.length ? "warning" : "success"} title={`${checked.taken} of ${count(checked.people, "person", "people")} can be taken`}>
          {checked.refused.length > 0 && (
            <ul className="space-y-1">
              {checked.refused.slice(0, SHOWN).map((r) => <li key={r.line}>Line {r.line}: {r.reason}</li>)}
              {checked.refused.length > SHOWN && <li>and {checked.refused.length - SHOWN} more</li>}
            </ul>
          )}
        </InlineAlert>
      )}
    </FormDialog>
  );
}
