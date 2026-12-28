import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Plus, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";

export interface EngineRegion {
  engine: string;
  region: string;
  /** More regions whose tables it may read when queries are routed by region. */
  serves?: string[];
}

function problemOf(rows: EngineRegion[]): string | null {
  const names = rows.map((r) => r.engine.trim().toLowerCase());
  if (rows.some((r) => !r.engine.trim() || !r.region.trim())) return "Fill in both fields of every row, or remove the row.";
  if (rows.some((r) => /\s/.test(r.engine.trim()) || /\s/.test(r.region.trim()))) return "Names cannot contain spaces.";
  if (new Set(names).size !== names.length) return "An engine is listed twice.";
  if (names.some((n) => n.startsWith("region:"))) return "An engine name cannot start with region:";
  return null;
}

/** Mount it only while it is open. */
export function EnginesDialog({ engines, onClose }: { engines: EngineRegion[]; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [rows, setRows] = useState<EngineRegion[]>(engines.length ? engines : [{ engine: "", region: "" }]);
  const [tried, setTried] = useState(false);
  const problem = problemOf(rows);
  const set = (i: number, change: Partial<EngineRegion>) => setRows(rows.map((r, at) => (at === i ? { ...r, ...change } : r)));

  const save = useMutation({
    mutationFn: () => api.put("/residency/engines", rows.map((r) => ({ engine: r.engine.trim(), region: r.region.trim(), serves: r.serves ?? [] }))),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform"] });
      notify.success("Engine regions saved");
      onClose();
    },
  });

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Where engines run</DialogTitle>
          <DialogDescription>
            Rules compare these regions with the ones they allow. An engine without a region is refused by every rule that covers it.
          </DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault();
            setTried(true);
            if (!problem) save.mutate();
          }}
        >
          <DialogBody className="space-y-3">
            {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
            {tried && problem && <InlineAlert tone="error">{problem}</InlineAlert>}
            <p className="text-xs text-muted-foreground">
              Use the engine's type, such as trino, or trino-name for a Trino in another region. Write mcp:name for a tool server, model:name for a language model, agent:subject for an agent, or search for the search service.
            </p>
            {rows.map((r, i) => (
              <div key={i} className="flex items-center gap-2">
                <Input aria-label={`Engine ${i + 1}`} value={r.engine} onChange={(e) => set(i, { engine: e.target.value })} placeholder="trino" maxLength={255} spellCheck={false} autoCapitalize="off" className="min-w-0 flex-[3] font-mono" />
                <Input aria-label={`Region of engine ${i + 1}`} value={r.region} onChange={(e) => set(i, { region: e.target.value })} placeholder="eu-west-1" maxLength={30} spellCheck={false} autoCapitalize="off" className="min-w-0 flex-[2] font-mono" />
                <Button type="button" size="icon-sm" variant="ghost" aria-label={`Remove ${r.engine || `engine ${i + 1}`}`} onClick={() => setRows(rows.filter((_, at) => at !== i))}><Trash2 /></Button>
              </div>
            ))}
            <Button type="button" size="sm" variant="outline" onClick={() => setRows([...rows, { engine: "", region: "" }])}><Plus />Add an engine</Button>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
