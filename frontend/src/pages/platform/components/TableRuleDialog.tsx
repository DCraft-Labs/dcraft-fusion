import { useState } from "react";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { FormField } from "@/pages/connectors/components/FormField";
import { useLakeTables, useSaveTableRule, useTableRules } from "../api";

const TEXT = {
  person_key: {
    title: "Person key",
    description: "The column that says whom a row is about, such as a customer number. An erasure removes the rows where it matches.",
    label: "Column",
    placeholder: "customer_id",
    max: 255,
  },
  region: {
    title: "Region",
    description: "Where this table is stored. Residency rules compare it with the regions they allow.",
    label: "Region",
    placeholder: "eu-west-1",
    max: 30,
  },
};

interface TableRuleDialogProps {
  tableRef: string;
  field: keyof typeof TEXT;
  onClose: () => void;
}

/** Sets one value of a table's rule. Mount it only while it is open. */
export function TableRuleDialog({ tableRef, field, onClose }: TableRuleDialogProps) {
  const rules = useTableRules();
  const tables = useLakeTables();
  const save = useSaveTableRule();
  const [typed, setTyped] = useState<string | null>(null);
  const text = TEXT[field];
  const value = typed ?? rules.data?.find((r) => r.table_ref === tableRef)?.[field] ?? "";
  const columns = tables.data?.find((t) => t.table_ref === tableRef)?.columns ?? [];
  const unknown = field === "person_key" && value.trim() && columns.length > 0 && !columns.includes(value.trim().toLowerCase());

  const submit = () =>
    save.mutate(
      { tableRef, change: { [field]: value.trim() || null } },
      {
        onSuccess: () => {
          notify.success(`${text.title} of ${tableRef} saved`);
          onClose();
        },
      },
    );

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle className="[overflow-wrap:anywhere]">{text.title} of {tableRef}</DialogTitle>
          <DialogDescription>{text.description}</DialogDescription>
        </DialogHeader>
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
          <FormField
            label={text.label}
            hint={unknown ? "The last measurement of this table did not find a column with this name." : "Leave it empty to remove it."}
          >
            {(control) => (
              <>
                <Input
                  {...control}
                  value={value}
                  onChange={(e) => setTyped(e.target.value)}
                  placeholder={text.placeholder}
                  maxLength={text.max}
                  list={field === "person_key" ? "table-rule-columns" : undefined}
                  autoComplete="off"
                  spellCheck={false}
                  className="font-mono"
                />
                <datalist id="table-rule-columns">{columns.map((c) => <option key={c} value={c} />)}</datalist>
              </>
            )}
          </FormField>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!rules.data}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
