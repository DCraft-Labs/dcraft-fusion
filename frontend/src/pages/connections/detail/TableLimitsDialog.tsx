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
import { NUMBERS, bodyOf, formOf, problemsOf, type TableCheck, type TableChecks } from "./table-checks";

interface Props {
  connectionId: string;
  checks: TableChecks;
  /** Null: the limits of all tables. */
  table: TableCheck | null;
  onClose: () => void;
}

const OFF_UNTIL_SWITCHED_ON = [
  {
    key: "check_values",
    label: "Look for values that seem wrong",
    hint: "Reads up to 5,000 rows of the copy every hour. Values of columns that may hold personal data are not shown or kept.",
  },
  {
    key: "check_links",
    label: "Look for rows that point at nothing",
    hint: "Every hour the key columns of this table and of the tables it points at are compared in the copy. A row may wait 60 minutes for the row it points at.",
  },
] as const;

/** Mounted anew for each table. An empty field means "as for all tables", and there "the usual". */
export function TableLimitsDialog({ connectionId, checks, table, onClose }: Props) {
  const queryClient = useQueryClient();
  const [form, setForm] = useState(() => formOf(table ? table.set : checks.all_tables));
  const problems = problemsOf(form);
  const without = (key: (typeof NUMBERS)[number]["key"]) => (table && checks.all_tables[key]) || checks.usual[key];
  const watchedWithout = table ? checks.all_tables.is_watched !== false : true;

  const save = useMutation({
    mutationFn: () => api.put(`/connections/${connectionId}/table-checks/limits`, bodyOf(form, table?.source_table ?? "")),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["connection", connectionId, "table-checks"] });
      onClose();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (Object.keys(problems).length === 0) save.mutate();
  };

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-lg">
        <form onSubmit={submit} noValidate className="contents">
          <DialogHeader>
            <DialogTitle>{table ? `Limits of ${table.source_table}` : "Limits of all tables"}</DialogTitle>
            <DialogDescription>
              {table ? "An empty field uses the limit of all tables." : "For every table of this connection without a limit of its own."}
            </DialogDescription>
          </DialogHeader>
          <DialogBody className="space-y-4">
            {save.isError && (
              <InlineAlert tone="error" title="Couldn't save the limits">
                {formatApiDetail(save.error)}
              </InlineAlert>
            )}
            <div className="space-y-1.5">
              <Label htmlFor="limit-watched">Check {table ? "this table" : "the tables"}</Label>
              <Select value={form.is_watched || "same"} onValueChange={(v) => setForm({ ...form, is_watched: v === "same" ? "" : (v as "yes" | "no") })}>
                <SelectTrigger id="limit-watched"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="same">{table ? `As all tables (${watchedWithout ? "yes" : "no"})` : "As usual (yes)"}</SelectItem>
                  <SelectItem value="yes">Yes</SelectItem>
                  <SelectItem value="no">No</SelectItem>
                </SelectContent>
              </Select>
            </div>
            {OFF_UNTIL_SWITCHED_ON.map(({ key, label, hint }) => (
              <div key={key} className="space-y-1.5">
                <Label htmlFor={`limit-${key}`}>{label}</Label>
                <Select value={form[key] || "same"} onValueChange={(v) => setForm({ ...form, [key]: v === "same" ? "" : (v as "yes" | "no") })}>
                  <SelectTrigger id={`limit-${key}`}><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="same">{table ? `As all tables (${checks.all_tables[key] ? "yes" : "no"})` : "As usual (no)"}</SelectItem>
                    <SelectItem value="yes">Yes</SelectItem>
                    <SelectItem value="no">No</SelectItem>
                  </SelectContent>
                </Select>
                <p className="text-xs text-muted-foreground">{hint}</p>
              </div>
            ))}
            {NUMBERS.map(({ key, max, label }) => (
              <div key={key} className="space-y-1.5">
                <Label htmlFor={`limit-${key}`}>{label}</Label>
                <Input
                  id={`limit-${key}`}
                  type="number"
                  min="1"
                  max={max}
                  value={form[key]}
                  onChange={(e) => setForm({ ...form, [key]: e.target.value })}
                  placeholder={String(without(key))}
                  aria-invalid={!!problems[key]}
                />
                {problems[key] && <p className="text-xs text-destructive">{problems[key]}</p>}
              </div>
            ))}
            {table && (
              <div className="space-y-1.5">
                <Label htmlFor="limit-column">Column that says when a row was written</Label>
                <Input
                  id="limit-column"
                  value={form.time_column}
                  maxLength={255}
                  onChange={(e) => setForm({ ...form, time_column: e.target.value })}
                  placeholder={table.time_column ? `Found: ${table.time_column}` : "For example updated_at"}
                />
                <p className="text-xs text-muted-foreground">
                  It needs an index at the source, unless the table is small. Without one the check says so and does not read the table.
                </p>
              </div>
            )}
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" loading={save.isPending}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
