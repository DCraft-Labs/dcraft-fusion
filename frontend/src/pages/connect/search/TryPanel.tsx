import { useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { Search } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Section } from "@/components/ui/section";
import { Switch } from "@/components/ui/switch";
import { FormField } from "@/pages/connectors/components/FormField";
import { count } from "@/pages/platform/labels";
import { AskerFields } from "./AskerFields";
import { lines, type Collection, type Tried } from "./api";

/** Shows which documents a person would find: their keys only, never what is in them. */
export function TryPanel({ c }: { c: Collection }) {
  const [question, setQuestion] = useState("");
  const [email, setEmail] = useState("");
  const [groups, setGroups] = useState("");
  const [next, setNext] = useState(false);
  const run = useMutation({
    mutationFn: () =>
      api.post<Tried>(`/search/collections/${c.collection_id}/try`, { question: question.trim(), email: email.trim() || null, groups: lines(groups), next: next && c.changing }).then((r) => r.data),
  });
  const found = run.data;
  return (
    <Section variant="panel" title="What would this person find?" description="You see the keys of the documents, not their texts. Each try is written into the audit log, without the question.">
      <form className="space-y-4" onSubmit={(e) => { e.preventDefault(); run.mutate(); }}>
        <FormField label="Question" required>
          {(control) => <Input {...control} value={question} maxLength={2000} onChange={(e) => setQuestion(e.target.value)} />}
        </FormField>
        <AskerFields email={email} groups={groups} onEmail={setEmail} onGroups={setGroups} />
        {c.changing && (
          <FormField label="Search the copy with the new model" hint="Callers do not get this copy until you switch.">
            {({ id, ...a11y }) => <Switch id={id} {...a11y} checked={next} onCheckedChange={setNext} />}
          </FormField>
        )}
        <Button type="submit" loading={run.isPending} disabled={!question.trim() || !!c.problem}><Search />Search</Button>
      </form>
      {run.error && <InlineAlert tone="error" title="The search did not work" className="mt-4">{formatApiDetail(run.error)}</InlineAlert>}
      {found && !run.isPending && (
        <div className="mt-4 space-y-2" role="status">
          <p className="text-ui font-medium">{found.documents.length === 0 ? "This person finds nothing" : `${count(found.documents.length, "document")} found, the best first`}</p>
          <ol className="list-inside list-decimal space-y-1 font-mono text-xs">{found.documents.map((d) => <li key={d} className="break-all">{d}</li>)}</ol>
          <p className="text-ui text-muted-foreground">
            Searched by {found.words_searched ? "meaning and words" : "meaning only"}, with the model {found.model}.
            {found.held_back > 0 && ` ${count(found.held_back, "piece")} held back by the second check.`} {found.note}
          </p>
        </div>
      )}
    </Section>
  );
}
