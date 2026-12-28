import { useState } from "react";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { FormField } from "@/pages/connectors/components/FormField";
import { count } from "../labels";
import { FormDialog } from "./FormDialog";
import { EFFECT, isApp, useSend, WILL, type Confirmation, type Part } from "./api-more";

const partText = (p: Part, erased: boolean) =>
  [
    `${p.name}: ${count(p.rows, "entry", "entries")}`,
    p.effect === "expires" && p.until ? `gone by ${p.until.slice(0, 10)}` : p.rows ? (erased ? EFFECT : WILL)[p.effect] ?? EFFECT[p.effect] ?? p.effect : "",
  ].filter(Boolean).join(", ");

export function PartList({ item }: { item: Confirmation }) {
  return (
    <>
      {item.parts.filter((p) => p.rows > 0).map((p) => <span key={`${p.name} ${p.how}`} className="block whitespace-normal break-words text-xs text-muted-foreground">{partText(p, item.erased)}</span>)}
      {item.proof && <span className="block whitespace-normal break-words text-xs text-muted-foreground">Proof: {item.proof.text}</span>}
    </>
  );
}

/** The second person sees how many rows or records go, and where. */
export function ApproveRows({ item, onClose }: { item: Confirmation; onClose: () => void }) {
  const [typed, setTyped] = useState("");
  const app = isApp(item.way);
  const send = useSend(app ? "Approved. The records are erased now" : "Approved. The rows are deleted now");
  return (
    <FormDialog
      title={app ? `Erase these records in ${item.name}?` : `Delete these rows in ${item.name}?`}
      description={
        app
          ? "They are erased in the application itself. This cannot be undone. If there is a record by then that was not there now, nothing is erased and you are asked again."
          : "They are deleted in the database itself. This cannot be undone. If there are more rows by then, nothing is deleted and you are asked again."
      }
      submit="Delete them"
      busy={send.isPending}
      valid={typed.trim().toLowerCase() === "delete" && !!item.looked_at}
      onClose={onClose}
      onSubmit={() => send.mutate({ path: `/privacy/confirmations/${item.privacy_confirmation_id}/approve`, body: { looked_at: item.looked_at } }, { onSuccess: onClose })}
    >
      {item.error && <InlineAlert tone="warning">{item.error}</InlineAlert>}
      <ul className="space-y-2 text-ui">
        {item.parts.map((p) => (
          <li key={`${p.name} ${p.how}`}>
            <span className="block break-words">{partText(p, false)}</span>
            {p.how && <span className="block text-xs text-muted-foreground">Found {p.how}</span>}
          </li>
        ))}
      </ul>
      {item.notes.map((text) => <InlineAlert key={text} tone="warning">{text}</InlineAlert>)}
      <FormField label="Type delete to go on" required>{(control) => <Input {...control} value={typed} onChange={(e) => setTyped(e.target.value)} />}</FormField>
    </FormDialog>
  );
}

/** The task does not name the person, so its owner can ask whether a value is the right one. */
export function CompareDialog({ item, onClose }: { item: Confirmation; onClose: () => void }) {
  const [person, setPerson] = useState("");
  const [same, setSame] = useState<boolean | null>(null);
  const send = useSend<{ same: boolean }>("");
  return (
    <FormDialog
      title="Is it this person?"
      description="Type the value you are about to delete, for example the e-mail address. It is compared and not stored."
      submit="Compare"
      busy={send.isPending}
      valid={!!person.trim()}
      onClose={onClose}
      onSubmit={() => send.mutate({ path: `/privacy/confirmations/${item.privacy_confirmation_id}/is-it`, body: { person: person.trim() } }, { onSuccess: (r) => setSame(r.same) })}
    >
      <FormField label="Value" required>{(control) => <Input {...control} value={person} autoComplete="off" onChange={(e) => { setPerson(e.target.value); setSame(null); }} />}</FormField>
      {same !== null && <InlineAlert tone={same ? "success" : "error"}>{same ? "Yes. The task is about this person." : "No. The task is about somebody else. Do not delete this."}</InlineAlert>}
    </FormDialog>
  );
}
