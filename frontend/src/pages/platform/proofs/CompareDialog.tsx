import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { FormField } from "@/pages/connectors/components/FormField";
import { FormDialog, Pick } from "../privacy/FormDialog";
import { PROOFS_KEY, usePlaces, type ComparableTable, type Run } from "./api";
import { VECTORS, kindName } from "./words";

const LOOK_BACK: [string, string][] = [["2", "2 hours"], ["6", "6 hours"], ["26", "26 hours"], ["72", "3 days"], ["192", "8 days"], ["744", "31 days"]];
const EVERY: [string, string][] = [["1", "Every hour"], ["6", "Every 6 hours"], ["24", "Every day"], ["168", "Every week"], ["720", "Every 30 days"]];
const WHOLE = "whole";
const PAID = ["snowflake", "bigquery"];
const TIMED = ["redshift", "motherduck"];

type Mode = "once" | "schedule" | "beside";
const TEXT: Record<Mode, { title: string; about: string; submit: string }> = {
  once: { title: "Compare with the source", about: "Reads both sides and finds rows that are missing, too many or different. This puts load on the source.", submit: "Compare" },
  schedule: { title: "Compare by schedule", about: "You get an alert when the copy differs, or when it could not be compared.", submit: "Save schedule" },
  beside: { title: "Compare beside another tool", about: "Compares this copy, and a table that another tool such as Debezium or Airbyte fills from the same source table, each with the source.", submit: "Compare both" },
};

/** Mount it only while it is open. */
export function CompareDialog({ table: t, mode, onClose }: { table: ComparableTable; mode: Mode; onClose: () => void }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [column, setColumn] = useState(WHOLE);
  const [back, setBack] = useState("26");
  const [every, setEvery] = useState("24");
  const [first, setFirst] = useState("");
  const [repair, setRepair] = useState(false);
  const [place, setPlace] = useState("");
  const [other, setOther] = useState({ schema: "", table: "", name: "", deleted_column: "", lag_minutes: "5" });
  const places = usePlaces(mode === "beside");

  const recent = column !== WHOLE;
  const gap = mode === "schedule" && recent && Number(back) <= Number(every);
  const lag = Number(other.lag_minutes);
  const valid = !gap && (mode !== "beside" || (!!place && !!other.schema.trim() && !!other.table.trim() && Number.isInteger(lag) && lag >= 0 && lag <= 60));
  const change = (field: keyof typeof other) => (e: { target: { value: string } }) => setOther({ ...other, [field]: e.target.value });

  const send = useMutation({
    mutationFn: () => {
      const body = {
        connection_id: t.connection_id,
        table_ref: t.table_ref,
        recent: recent ? { time_column: column, hours: Number(back) } : null,
        repair,
        other: mode === "beside"
          ? { destination_id: place, schema: other.schema.trim(), table: other.table.trim(), name: other.name.trim(), deleted_column: other.deleted_column.trim(), lag_minutes: lag }
          : null,
      };
      return mode === "schedule"
        ? api.post("/proofs/schedules", { ...body, every_hours: Number(every), first_at: first ? new Date(first).toISOString() : null })
        : api.post<Run>("/proofs/runs", body);
    },
    onSuccess: ({ data }) => {
      queryClient.invalidateQueries({ queryKey: PROOFS_KEY });
      if (mode === "schedule") notify.success("Schedule saved");
      onClose();
      if (mode !== "schedule") navigate(`/comparisons/${(data as Run).proof_run_id}`);
    },
  });

  return (
    <FormDialog title={TEXT[mode].title} description={TEXT[mode].about} submit={TEXT[mode].submit} busy={send.isPending} valid={valid} onSubmit={() => send.mutate()} onClose={onClose}>
      {send.isError && <InlineAlert tone="error" title="This was not accepted">{formatApiDetail(send.error)}</InlineAlert>}
      <p className="text-ui"><span className="break-all font-mono font-medium">{t.table_ref}</span> <span className="text-muted-foreground">in {kindName(t.copy_kind)}, {t.copy_name}</span></p>
      {t.time_columns.length > 0 && (
        <FormField label="Rows" hint={recent ? "Finds rows with a new time that are missing or different. It does not find changes and deletes of older rows, so compare the whole table now and then too." : undefined}>
          {(control) => <Pick {...control} value={column} onChange={setColumn} options={[[WHOLE, "The whole table"], ...t.time_columns.map((c): [string, string] => [c, `Only rows with a new time in ${c}`])]} />}
        </FormField>
      )}
      {recent && (
        <FormField label="How far back" error={gap ? "Look back further than the time between two comparisons. Otherwise changes between them are never compared." : undefined}
          hint={t.read_whole ? "This source has no quick way to such rows, so it is read as a whole all the same." : "Without an index on this column the source still reads the whole table."}>
          {(control) => <Pick {...control} value={back} onChange={setBack} options={LOOK_BACK} />}
        </FormField>
      )}
      {mode === "schedule" && (
        <>
          <FormField label="How often">{(control) => <Pick {...control} value={every} onChange={setEvery} options={EVERY} />}</FormField>
          <FormField label="First time" optional hint="Empty means now. Choose a quiet hour: later ones follow in the same rhythm.">
            {(control) => <Input {...control} type="datetime-local" value={first} onChange={(e) => setFirst(e.target.value)} />}
          </FormField>
        </>
      )}
      {mode !== "beside" && (
        <FormField label="Load wrong rows again" hint={t.why_no_repair ?? "Only the rows that differ are read at the source and sent once more. Rows that the source does not have are removed from the copy. Erased people stay away, and nothing happens under a legal hold."}>
          {(control) => <div><Switch {...control} checked={repair} onCheckedChange={setRepair} disabled={!!t.why_no_repair} /></div>}
        </FormField>
      )}
      {mode === "beside" && (
        <>
          <FormField label="Where is the other table?" required hint={places.data?.length === 0 ? "No destination can be read. Add the database of the other tool as a destination first." : "Add the database of the other tool as a destination if it is not in the list."}>
            {(control) => <Pick {...control} value={place} onChange={setPlace} placeholder="Choose a destination" options={(places.data ?? []).map((p) => [p.destination_id, `${p.name} (${kindName(p.kind)})`])} />}
          </FormField>
          <div className="grid gap-4 sm:grid-cols-2">
            <FormField label="Schema" required>{(control) => <Input {...control} value={other.schema} onChange={change("schema")} maxLength={255} autoComplete="off" spellCheck={false} />}</FormField>
            <FormField label="Table" required>{(control) => <Input {...control} value={other.table} onChange={change("table")} maxLength={255} autoComplete="off" spellCheck={false} />}</FormField>
            <FormField label="Name of the tool" optional>{(control) => <Input {...control} value={other.name} onChange={change("name")} maxLength={100} placeholder="Debezium" autoComplete="off" />}</FormField>
            <FormField label="Column that marks deleted rows" optional hint="Such as __deleted or _ab_cdc_deleted_at.">
              {(control) => <Input {...control} value={other.deleted_column} onChange={change("deleted_column")} maxLength={255} autoComplete="off" spellCheck={false} />}
            </FormField>
          </div>
          <FormField label="Minutes the other tool may be behind" hint="A row that differs is looked at again after this time before it counts. 0 to 60.">
            {(control) => <Input {...control} type="number" min={0} max={60} value={other.lag_minutes} onChange={change("lag_minutes")} />}
          </FormField>
        </>
      )}
      {PAID.includes(t.copy_kind ?? "") && <InlineAlert tone="warning">{kindName(t.copy_kind)} charges for the data that is read{recent ? "." : ". The whole table is read each time."}</InlineAlert>}
      {TIMED.includes(t.copy_kind ?? "") && <InlineAlert tone="warning">{kindName(t.copy_kind)} can charge for the time that a query runs{recent ? "." : ". The whole table is read each time."}</InlineAlert>}
      {VECTORS.includes(t.copy_kind ?? "") && <InlineAlert tone="info">In a vector store the number of documents and their versions are compared, not each value.</InlineAlert>}
    </FormDialog>
  );
}
