import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";

export interface CheckAnswer {
  check_id: string | null;
  status: "not_needed" | "passed" | "needs_person" | "confirmed" | "refused";
  table_ref: string | null;
  /** `asks`: a person has to say yes to it. */
  findings: { kind: string; text: string; asks: boolean }[];
  sample_rows: number;
}

function Table({ answer }: { answer: CheckAnswer }) {
  const ordered = [...answer.findings].sort((a, b) => Number(b.asks) - Number(a.asks));
  return (
    <InlineAlert tone={answer.status === "refused" ? "error" : "warning"} title={<span className="[overflow-wrap:anywhere]">{answer.table_ref}</span>}>
      <ul className="list-disc space-y-1 pl-5 [overflow-wrap:anywhere]">
        {ordered.map((f) => (
          <li key={f.text} className={f.asks ? undefined : "text-muted-foreground"}>{f.text}</li>
        ))}
      </ul>
      {answer.sample_rows > 0 && <p className="mt-1.5 text-xs text-muted-foreground">Tried on {formatNumber(answer.sample_rows)} rows of the source.</p>}
    </InlineAlert>
  );
}

/** What a change of a running connection would do, and the question whether to save it anyway. */
export function TransformCheckDialog({ found, open, onDecide }: { found: CheckAnswer[]; open: boolean; onDecide: (yes: boolean) => void }) {
  const tables = (
    <div className="max-h-[50vh] space-y-3 overflow-y-auto" tabIndex={0} role="group" aria-label="What the check found">
      {found.map((a) => (
        <Table key={a.check_id} answer={a} />
      ))}
    </div>
  );
  const close = (next: boolean) => !next && onDecide(false);

  if (found.some((a) => a.status === "refused"))
    return (
      <Dialog open={open} onOpenChange={close}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>These settings cannot be saved</DialogTitle>
            <DialogDescription>The connection is running and would stop with them. Nothing was changed.</DialogDescription>
          </DialogHeader>
          {tables}
          <DialogFooter>
            <Button onClick={() => onDecide(false)}>Back to the settings</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  return (
    <ConfirmDialog
      open={open}
      onOpenChange={close}
      title="This change needs your decision"
      description="The connection is running, and nothing was saved yet. A few rows of the source cannot show everything. Your decision is kept in the evidence."
      confirmLabel="Save it anyway"
      cancelLabel="Do not save"
      onConfirm={() => onDecide(true)}
    >
      {tables}
    </ConfirmDialog>
  );
}
