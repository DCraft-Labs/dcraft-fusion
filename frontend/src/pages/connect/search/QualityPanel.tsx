import { useState } from "react";
import { ListChecks, Play } from "lucide-react";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { FormField } from "@/pages/connectors/components/FormField";
import { isOpen } from "@/pages/platform/api";
import { JobBadge } from "@/pages/platform/components/badges";
import { ListField } from "@/pages/platform/components/ListField";
import { AskerFields } from "./AskerFields";
import { lines, post, useQuality, useQuestions, useSend, type Collection, type Quality, type Question, type Run } from "./api";

type QualityRun = Run<{ now: Quality; next: Quality }>;

const share = (q: Quality | undefined) => (q ? `${formatNumber(q.found)} of ${formatNumber(q.questions)}` : <span className="text-faint">—</span>);
const documents = (q: Quality | undefined) => (q ? `${formatNumber(q.found_documents)} of ${formatNumber(q.expected_documents)}` : <span className="text-faint">—</span>);

const runColumns: DataTableColumn<QualityRun>[] = [
  { id: "at", header: "Run", mobile: "primary", cell: (r) => <RelativeTime date={r.created_at} /> },
  { id: "status", header: "Status", width: "120px", mobile: "status", cell: (r) => <JobBadge status={r.status} /> },
  { id: "model", header: "Model", cell: (r) => r.result.now?.model ?? r.error ?? "" },
  { id: "found", header: "Questions answered", cell: (r) => share(r.result.now) },
  { id: "documents", header: "Documents found", cell: (r) => documents(r.result.now) },
  { id: "next", header: "With the new model", cell: (r) => (r.result.next ? <>{share(r.result.next)} ({r.result.next.model})</> : <span className="text-faint">—</span>) },
];

function place(run: QualityRun | undefined, which: "now" | "next", id: string) {
  const one = run?.result[which]?.each.find((e) => e.question_id === id);
  if (!one) return <span className="text-faint">Not run</span>;
  if (one.note) return <span className="whitespace-normal text-muted-foreground">{one.note}</span>;
  return one.rank > 0 ? `Place ${one.rank}, ${one.found} of ${one.expected}` : <span className="text-destructive">Not found</span>;
}

function AddQuestion({ c, onDone }: { c: Collection; onDone: () => void }) {
  const [question, setQuestion] = useState("");
  const [expected, setExpected] = useState("");
  const [email, setEmail] = useState("");
  const [groups, setGroups] = useState("");
  const add = useSend(async () => {
    await post(`/search/collections/${c.collection_id}/questions`, { question: question.trim(), documents: lines(expected), email: email.trim() || null, groups: lines(groups) });
    onDone();
  }, "Question added", "The question was not added");
  return (
    <form className="space-y-4 rounded-md border border-border p-4" onSubmit={(e) => { e.preventDefault(); add.mutate(undefined); }}>
      <FormField label="Question" required hint="It is stored as you write it. Leave out personal data.">
        {(control) => <Input {...control} value={question} maxLength={2000} onChange={(e) => setQuestion(e.target.value)} />}
      </FormField>
      <ListField label="Expected documents" required hint="Their keys at the source, one per line. Use Try it to see keys." value={expected} onChange={setExpected} />
      <AskerFields email={email} groups={groups} onEmail={setEmail} onGroups={setGroups} />
      <div className="flex gap-2">
        <Button type="submit" size="sm" loading={add.isPending} disabled={!question.trim() || lines(expected).length === 0}>Add</Button>
        <Button type="button" size="sm" variant="outline" onClick={onDone}>Cancel</Button>
      </div>
    </form>
  );
}

/** Questions with known answers, and how many of them are found before and after a change. */
export function QualityPanel({ c }: { c: Collection }) {
  const questions = useQuestions(c.collection_id);
  const runs = useQuality(c.collection_id);
  const [adding, setAdding] = useState(false);
  const run = useSend(() => post(`/search/collections/${c.collection_id}/quality`), undefined, "The check was not started");
  const remove = useSend((id: string) => api.delete(`/search/collections/${c.collection_id}/questions/${id}`), "Question removed", "The question was not removed");
  const last = runs.data?.find((r) => r.status === "succeeded");
  const hasNext = !!last?.result.next;

  const columns: DataTableColumn<Question>[] = [
    { id: "question", header: "Question", mobile: "primary", cell: (q) => <span className="whitespace-normal font-medium">{q.question}</span> },
    { id: "documents", header: "Expected", cell: (q) => <span className="whitespace-normal break-all font-mono text-xs">{q.documents.join(", ")}</span> },
    { id: "as", header: "Asked as", cell: (q) => [q.email, ...q.groups].filter(Boolean).join(", ") || "Anyone" },
    { id: "now", header: "Last run", cell: (q) => place(last, "now", q.question_id) },
    ...(hasNext ? [{ id: "next", header: "New model", cell: (q: Question) => place(last, "next", q.question_id) }] : []),
  ];
  return (
    <div className="space-y-6">
      <Section
        title="Test questions"
        description="A question counts as answered when one of its documents is among the first ten hits."
        actions={
          <div className="flex gap-2">
            <Button size="sm" variant="outline" disabled={adding} onClick={() => setAdding(true)}>Add a question</Button>
            <Button size="sm" loading={run.isPending || !!runs.data?.some(isOpen)} disabled={!questions.data?.length || !!c.problem} onClick={() => run.mutate(undefined)}><Play />Run the check</Button>
          </div>
        }
      >
        <div className="space-y-3">
          {runs.data?.[0]?.status === "failed" && <InlineAlert tone="error" title="The last check failed">{runs.data[0].error}</InlineAlert>}
          {adding && <AddQuestion c={c} onDone={() => setAdding(false)} />}
          <DataTable
            caption="Test questions"
            data={questions.data}
            columns={columns}
            rowKey={(q) => q.question_id}
            loading={questions.isLoading}
            error={loadFailed(questions) ? questions.error ?? true : undefined}
            onRetry={() => questions.refetch()}
            rowActions={(q) => <Button size="xs" variant="outline" disabled={remove.isPending} aria-label={`Remove the question ${q.question}`} onClick={() => remove.mutate(q.question_id)}>Remove</Button>}
            empty={<EmptyState variant="plain" icon={<ListChecks />} title="No test questions yet" description="Add questions whose documents you know. Run the check before and after you change the model or the pieces." />}
          />
        </div>
      </Section>
      {!!runs.data?.length && (
        <Section title="Earlier runs">
          <DataTable caption="Earlier runs" data={runs.data} columns={runColumns} rowKey={(r) => r.job_id} />
        </Section>
      )}
    </div>
  );
}
