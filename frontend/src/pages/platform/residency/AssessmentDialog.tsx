import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { get } from "../api";
import { downloadFile } from "../components/download";
import { ASSESSMENTS, type Assessed } from "./assessments";

interface Facts {
  tables: string[];
  personal_columns: string[];
  kinds: string[];
  unchecked: number | null;
  from_regions: string[];
  to_regions: string[];
  hidden: string[];
  keys: string[];
  allowed: boolean;
  reason: string;
}
interface Form {
  facts: Facts;
  note: string;
  questions: { key: string; question: string; help: string; answer: string }[];
  review_on: string;
  open_id: string | null;
  open: "draft" | "asked" | null;
  remark: string | null;
  may_decide: boolean;
  history: { transfer_assessment_id: string; state: string; written_by: string; approved_by: string | null; approved_at: string | null; review_on: string }[];
}

const some = (values: string[]) => (values.length ? `${values.slice(0, 30).join(", ")}${values.length > 30 ? ` and ${values.length - 30} more` : ""}` : "None known");

function Known({ facts: f }: { facts: Facts }) {
  const rows: [string, string][] = [
    ["Tables", some(f.tables)],
    ["Personal columns", some(f.personal_columns)],
    ["Kinds of data", some(f.kinds)],
    ["Columns nobody checked", f.unchecked === null ? "Not known how many" : String(f.unchecked)],
    ["Regions", `${f.from_regions.join(" and ") || "not known"} to ${f.to_regions.join(" and ") || "not known"}`],
    ["Hidden by our steps", some(f.hidden)],
    ["Encryption keys", some(f.keys)],
    ["Residency rules", f.allowed ? "Allow it" : f.reason],
  ];
  return (
    <dl className="grid grid-cols-[minmax(8rem,auto)_1fr] gap-x-4 gap-y-1 text-ui">
      {rows.map(([name, value]) => <div key={name} className="contents"><dt className="text-muted-foreground">{name}</dt><dd className="[overflow-wrap:anywhere]">{value}</dd></div>)}
    </dl>
  );
}

function Fields({ form, transfer: t, onClose }: { form: Form; transfer: Assessed; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [answers, setAnswers] = useState(() => Object.fromEntries(form.questions.map((q) => [q.key, q.answer])));
  const [review, setReview] = useState(form.review_on);
  const [remark, setRemark] = useState("");
  const waits = form.open === "asked";
  const [locked, setLocked] = useState(waits);
  const complete = form.questions.every((q) => answers[q.key]?.trim());
  const done = (text: string) => () => {
    queryClient.invalidateQueries({ queryKey: ASSESSMENTS });
    notify.success(text);
    onClose();
  };
  const write = async () => (await api.put<{ transfer_assessment_id: string }>("/residency/assessments", { connection_id: t.connection_id, place: t.place, answers, review_on: review })).data.transfer_assessment_id;
  const save = useMutation({ mutationFn: write, onSuccess: done("Draft saved") });
  const ask = useMutation({ mutationFn: async () => api.post(`/residency/assessments/${await write()}/ask`), onSuccess: done("Asked. Another person has to approve it"), onError: () => queryClient.invalidateQueries({ queryKey: ASSESSMENTS }) });
  const decide = useMutation({
    mutationFn: (approve: boolean) => api.post(`/residency/assessments/${form.open_id}/decision`, { approve, remark }),
    onSuccess: (_, approve) => done(approve ? "Approved" : "Sent back")(),
  });
  const busy = save.isPending || ask.isPending || decide.isPending;
  const error = save.error ?? ask.error ?? decide.error;
  return (
    <form className="contents" onSubmit={(e) => { e.preventDefault(); if (!locked) ask.mutate(); }}>
      <DialogBody className="space-y-5">
        <InlineAlert tone="warning" title="A lawyer must check this">{form.note}</InlineAlert>
        {form.remark && !waits && <InlineAlert tone="info" title="Sent back">{form.remark}</InlineAlert>}
        <section className="space-y-2">
          <h3 className="font-medium">What we know from the connection</h3>
          <Known facts={form.facts} />
        </section>
        {form.questions.map((q) => (
          <FormField key={q.key} label={q.question} required hint={q.help}>
            {(control) => <Textarea {...control} rows={3} maxLength={10000} readOnly={locked} value={answers[q.key]} onChange={(e) => setAnswers({ ...answers, [q.key]: e.target.value })} />}
          </FormField>
        ))}
        <FormField label="Review on" required hint="At most three years away. An alert comes two weeks before.">
          {(control) => <Input {...control} type="date" readOnly={locked} value={review} onChange={(e) => setReview(e.target.value)} className="w-48" />}
        </FormField>
        {form.may_decide && locked && (
          <FormField label="Remark" optional hint="Say what is missing if you send it back.">
            {(control) => <Textarea {...control} rows={2} maxLength={2000} value={remark} onChange={(e) => setRemark(e.target.value)} />}
          </FormField>
        )}
        {form.history.length > 0 && (
          <section className="space-y-1 text-ui">
            <h3 className="font-medium">Approved before</h3>
            <ul className="space-y-1">
              {form.history.map((h) => (
                <li key={h.transfer_assessment_id} className="flex flex-wrap items-center gap-2">
                  {h.approved_at?.slice(0, 10)}: written by {h.written_by}, approved by {h.approved_by}{h.state === "replaced" && ", replaced since"}
                  <Button type="button" size="xs" variant="ghost" onClick={() => downloadFile(`/residency/assessments/${h.transfer_assessment_id}/export`, "transfer-assessment.html")}>Export</Button>
                </li>
              ))}
            </ul>
          </section>
        )}
        {error && <InlineAlert tone="error" title="That did not work">{formatApiDetail(error)}</InlineAlert>}
      </DialogBody>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose} disabled={busy}>Close</Button>
        {form.open_id && <Button type="button" variant="outline" disabled={busy} onClick={() => downloadFile(`/residency/assessments/${form.open_id}/export`, "transfer-assessment.html")}>Export the saved text</Button>}
        {locked ? (
          <>
            <Button type="button" variant="outline" disabled={busy} onClick={() => setLocked(false)}>Change it</Button>
            {form.may_decide && <Button type="button" variant="outline" loading={decide.isPending && decide.variables === false} disabled={busy} onClick={() => decide.mutate(false)}>Send back</Button>}
            {form.may_decide && <Button type="button" loading={decide.isPending && decide.variables === true} disabled={busy} onClick={() => decide.mutate(true)}>Approve</Button>}
          </>
        ) : (
          <>
            <Button type="button" variant="outline" loading={save.isPending} disabled={busy || !review} onClick={() => save.mutate()}>Save draft</Button>
            <Button type="submit" loading={ask.isPending} disabled={busy || !complete || !review}>Ask for approval</Button>
          </>
        )}
      </DialogFooter>
    </form>
  );
}

export function AssessmentDialog({ transfer: t, onClose }: { transfer: Assessed; onClose: () => void }) {
  const query = useQuery({
    queryKey: [...ASSESSMENTS, "form", t.connection_id, t.place],
    queryFn: () => get<Form>("/residency/assessments/form", { connection_id: t.connection_id, place: t.place }),
    gcTime: 0,
    refetchOnWindowFocus: false, // what is being typed must not be replaced
  });
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>May this data leave?</DialogTitle>
          <DialogDescription>{t.connection}: from {t.from} to {t.to}. Somebody who did not write in it has to approve it.</DialogDescription>
        </DialogHeader>
        {query.data ? <Fields form={query.data} transfer={t} onClose={onClose} /> : (
          <DialogBody>{query.isError ? <InlineAlert tone="error" title="It could not be loaded">{formatApiDetail(query.error)}</InlineAlert> : <p className="text-muted-foreground">Loading</p>}</DialogBody>
        )}
      </DialogContent>
    </Dialog>
  );
}
