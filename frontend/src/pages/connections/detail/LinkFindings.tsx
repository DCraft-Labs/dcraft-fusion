import { useState, type FormEvent } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { formatNumber } from "@/lib/utils";
import type { Link, TableCheck } from "./table-checks";

const FROM: Record<Link["origin"], string> = { source: "a foreign key of the source", name: "guessed from the names", person: "added by hand" };

function Result({ link }: { link: Link }) {
  if (link.problem && link.orphan_rows === null) return <span className="text-muted-foreground"> {link.problem}</span>;
  if (!link.checked_at) return <span className="text-muted-foreground"> not compared yet</span>;
  return (
    <>
      {link.orphan_rows ? (
        <span className={link.state === "checked" ? "text-[var(--status-failed)]" : ""}>
          : {formatNumber(link.orphan_rows)} rows point at nothing{link.examples.length > 0 && `, for example ${link.examples.join(", ")}`}
        </span>
      ) : (
        <span className="text-muted-foreground">
          : no row points at nothing
          {link.on_the_way > 0 && `, ${link.on_the_way} value${link.on_the_way === 1 ? "" : "s"} may still arrive (${link.wait_minutes} minutes)`}
        </span>
      )}
      {link.problem && <span className="text-muted-foreground"> {link.problem}</span>}
    </>
  );
}

const columns = (text: string) => text.split(",").map((c) => c.trim()).filter(Boolean);

function AddLink({ connectionId, table, tables, onClose }: { connectionId: string; table: string; tables: string[]; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [form, setForm] = useState({ child: "", parent: "", key: "id" });
  const save = useMutation({
    mutationFn: () =>
      api.post(`/connections/${connectionId}/table-checks/links`, {
        child_table: table,
        child_columns: columns(form.child),
        parent_table: form.parent,
        parent_columns: columns(form.key),
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["connection", connectionId, "table-checks"] });
      onClose();
    },
  });
  const complete = columns(form.child).length > 0 && columns(form.child).length === columns(form.key).length && form.parent !== "";
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (complete) save.mutate();
  };

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-lg">
        <form onSubmit={submit} noValidate className="contents">
          <DialogHeader>
            <DialogTitle>Add a link of {table}</DialogTitle>
            <DialogDescription>Which columns of this table point at which table. For more than one column, separate them with commas.</DialogDescription>
          </DialogHeader>
          <DialogBody className="space-y-4">
            {save.isError && (
              <InlineAlert tone="error" title="Couldn't add the link">
                {formatApiDetail(save.error)}
              </InlineAlert>
            )}
            <div className="space-y-1.5">
              <Label htmlFor="link-child">Columns of this table</Label>
              <Input id="link-child" value={form.child} placeholder="customer_id" onChange={(e) => setForm({ ...form, child: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="link-parent">Point at the table</Label>
              <Select value={form.parent} onValueChange={(parent) => setForm({ ...form, parent })}>
                <SelectTrigger id="link-parent"><SelectValue placeholder="Choose a table" /></SelectTrigger>
                <SelectContent>
                  {tables.map((t) => (
                    <SelectItem key={t} value={t}>{t}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="link-key">Its columns</Label>
              <Input id="link-key" value={form.key} onChange={(e) => setForm({ ...form, key: e.target.value })} />
            </div>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!complete}>Add</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** Where rows of a table point, and whether what they point at is there. */
export function LinkFindings({ connectionId, check, tables }: { connectionId: string; check: TableCheck; tables: string[] }) {
  const [adding, setAdding] = useState(false);
  const queryClient = useQueryClient();
  const set = useMutation({
    mutationFn: ({ link, state }: { link: Link; state: "checked" | "refused" }) =>
      api.put(`/connections/${connectionId}/table-checks/links/${link.table_link_id}`, { state }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["connection", connectionId, "table-checks"] }),
  });
  const shown = check.links.filter((l) => l.state !== "refused");

  return (
    <span className="mt-1 block text-xs">
      {shown.map((l) => (
        <span key={l.table_link_id} className="mb-1 block">
          <span className="block">
            <span className="font-mono">{l.child_columns.join(", ")}</span> → <span className="font-mono">{l.parent_table}</span>
            <Result link={l} />
            <span className="text-muted-foreground"> · {FROM[l.origin]}</span>
          </span>
          <span className="flex gap-1">
            {l.state === "proposed" && (
              <Button size="xs" variant="ghost" disabled={set.isPending} onClick={() => set.mutate({ link: l, state: "checked" })}>
                It is a link: tell me
              </Button>
            )}
            <Button size="xs" variant="ghost" disabled={set.isPending} onClick={() => set.mutate({ link: l, state: "refused" })}>
              Not a link
            </Button>
          </span>
        </span>
      ))}
      {set.error != null && <span className="block text-[var(--status-failed)]">{formatApiDetail(set.error)}</span>}
      <Button size="xs" variant="link" className="h-auto px-0" onClick={() => setAdding(true)}>
        Add a link
      </Button>
      {adding && <AddLink connectionId={connectionId} table={check.source_table} tables={tables} onClose={() => setAdding(false)} />}
    </span>
  );
}
