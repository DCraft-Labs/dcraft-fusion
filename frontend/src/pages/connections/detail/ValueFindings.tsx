import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { formatNumber } from "@/lib/utils";
import type { Finding, TableCheck } from "./table-checks";

const WORDS: Record<Finding["kind"], string> = {
  sentinel: "a number that may stand for no value",
  placeholder_date: "a date nobody meant",
  number_text: "numbers kept as text",
  empty_text: "texts that say nothing",
  spellings: "one thing written in several ways",
};

const said = (e: Finding["examples"][number]) => (Array.isArray(e) ? e.map((x) => `"${x}"`).join(" and ") : `"${e}"`);

function Row({ finding }: { finding: Finding }) {
  return (
    <span className="block text-xs">
      <span className="font-mono">{finding.column}</span>: {WORDS[finding.kind]}, in {formatNumber(finding.rows)} of {formatNumber(finding.of)} rows
      {finding.hidden && " (values not shown: the column may hold personal data)"}
      {finding.examples.length > 0 && <span className="text-muted-foreground">, for example {finding.examples.slice(0, 2).map(said).join("; ")}</span>}
    </span>
  );
}

/** What was found in the rows of the copy, and what a person can say about it. */
export function ValueFindings({ connectionId, check }: { connectionId: string; check: TableCheck }) {
  const [looking, setLooking] = useState(false);
  const [showNormal, setShowNormal] = useState(false);
  const queryClient = useQueryClient();
  const path = `/connections/${connectionId}/table-checks/values`;
  const done = () => queryClient.invalidateQueries({ queryKey: ["connection", connectionId, "table-checks"] });
  const named = (f: Finding) => ({ source_table: check.source_table, column: f.column, kind: f.kind });
  const normal = useMutation({ mutationFn: (f: Finding) => api.put(`${path}/normal`, { ...named(f), normal: !f.normal }), onSuccess: done });
  const rule = useMutation({ mutationFn: (f: Finding) => api.post(`${path}/rule`, named(f)) });
  const look = useMutation({
    mutationFn: () => api.post<{ rows: number; findings: Finding[] }>(`${path}/look`, { source_table: check.source_table }).then((r) => r.data),
  });

  const open = check.findings.filter((f) => !f.normal);
  const quiet = check.findings.length - open.length;
  const failed = normal.error ?? rule.error;

  return (
    <span className="mt-1 block">
      {check.check_values && !check.values_at && <span className="block text-xs text-muted-foreground">Values not looked at yet</span>}
      {check.values_problem && <span className="block text-xs text-muted-foreground">{check.values_problem}</span>}
      {(showNormal ? check.findings : open).map((f) => (
        <span key={`${f.column}:${f.kind}`} className="mb-1 block">
          <Row finding={f} />
          <span className="flex gap-1">
            <Button size="xs" variant="ghost" disabled={normal.isPending} onClick={() => normal.mutate(f)}>
              {f.normal ? "Report it again" : "That is normal"}
            </Button>
            {f.rule && !f.normal && (
              <Button size="xs" variant="ghost" disabled={rule.isPending} onClick={() => rule.mutate(f)}>
                {rule.isSuccess && rule.variables?.column === f.column && rule.variables.kind === f.kind ? "In the data contract" : "Add to data contract"}
              </Button>
            )}
          </span>
        </span>
      ))}
      {failed != null && <span className="block text-xs text-[var(--status-failed)]">{formatApiDetail(failed)}</span>}
      {quiet > 0 && (
        <Button size="xs" variant="link" className="h-auto px-0" onClick={() => setShowNormal(!showNormal)}>
          {showNormal ? "Hide" : "Show"} {quiet} marked as normal
        </Button>
      )}
      <Button
        size="xs"
        variant="link"
        className="h-auto px-0"
        onClick={() => {
          setLooking(true);
          look.mutate();
        }}
      >
        Look at source rows
      </Button>
      {looking && (
        <Dialog open onOpenChange={(o) => !o && setLooking(false)}>
          <DialogContent className="max-w-lg">
            <DialogHeader>
              <DialogTitle>Values of {check.source_table}</DialogTitle>
              <DialogDescription>A few rows of the source, looked at now. Nothing of them is kept.</DialogDescription>
            </DialogHeader>
            <DialogBody className="space-y-2">
              {look.isPending && <p className="text-ui text-muted-foreground">Reading rows from the source…</p>}
              {look.isError && (
                <InlineAlert tone="error" title="Couldn't look at the source">
                  {formatApiDetail(look.error)}
                </InlineAlert>
              )}
              {look.data && (
                <>
                  <p className="text-ui text-muted-foreground">
                    {formatNumber(look.data.rows)} rows looked at.
                    {look.data.findings.length === 0 && " Nothing seems wrong in them."}
                  </p>
                  {look.data.findings.map((f) => (
                    <Row key={`${f.column}:${f.kind}`} finding={f} />
                  ))}
                </>
              )}
            </DialogBody>
            <DialogFooter>
              <Button variant="outline" onClick={() => setLooking(false)}>Close</Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </span>
  );
}
